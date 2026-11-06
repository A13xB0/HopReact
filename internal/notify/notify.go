// Package notify drains the outbox: it turns queued transitions into
// Discord DMs.
//
// It is separate from the poller on purpose. The poller decides what is
// true; this decides how and when to say it. That split is what gives us
// retries with backoff, batching several transitions into one message, and —
// most importantly — a place to notice that a user has become unreachable
// and stop hammering Discord about it.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"hopreact/internal/corescope"
	"hopreact/internal/discord"
	"hopreact/internal/poller"
	"hopreact/internal/store"
	"hopreact/internal/weather"
)

// maxAttempts is how many times a message is retried before being
// abandoned. With the store's exponential backoff this spans hours, which is
// long enough to ride out a Discord incident.
const maxAttempts = 8

// Sender is the part of the Discord client this package needs, narrowed so
// tests can substitute a recorder.
type Sender interface {
	Send(ctx context.Context, userID string, m discord.Message) error
}

// Notifier drains queued notifications.
type Notifier struct {
	Store   *store.Store
	Sender  Sender
	Log     *slog.Logger
	BaseURL string
	Now     store.Clock
	// ScopeURL is CoreScope's address, for the battery chart links.
	ScopeURL string
	// Loc names the days in battery messages and ends each day for the
	// trend. Nil means UTC.
	Loc *time.Location
	// Weather adds the coming week's forecast to low and critical alerts.
	// Nil leaves it out.
	Weather *weather.Service
	// Scope, when set, gives that forecast a longer history to learn from
	// than the week an alert carries.
	Scope *corescope.Client
	// Climate adds the 3-month outlook to low and critical alerts.
	Climate *weather.Climate
}

// DrainOnce sends everything currently due.
//
// Messages are grouped per user so someone whose five repeaters all went
// down in the same poll gets one DM listing them, not five pings. That is a
// courtesy, but it is also a structural limit on how much noise any single
// event can generate.
func (n *Notifier) DrainOnce(ctx context.Context, limit int) (sent int, err error) {
	pending, err := n.Store.PendingNotifications(ctx, limit)
	if err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return 0, nil
	}

	byUser := map[int64][]store.Notification{}
	var order []int64
	for _, msg := range pending {
		if _, seen := byUser[msg.UserID]; !seen {
			order = append(order, msg.UserID)
		}
		byUser[msg.UserID] = append(byUser[msg.UserID], msg)
	}

	for _, userID := range order {
		group := byUser[userID]
		msg := n.compose(ctx, userID, group)
		discordID := group[0].DiscordID

		sendErr := n.Sender.Send(ctx, discordID, msg)
		switch {
		case sendErr == nil:
			for _, m := range group {
				if err := n.Store.MarkNotificationSent(ctx, m.ID); err != nil {
					return sent, err
				}
			}
			sent += len(group)
			// A successful send is also proof the user is reachable again,
			// which clears any previously recorded delivery problem.
			if err := n.Store.SetDMStatus(ctx, userID, true, ""); err != nil {
				return sent, err
			}

		case errors.Is(sendErr, discord.ErrUndeliverable):
			// They left the alert server, blocked the bot, or turned off DMs
			// from server members. Retrying cannot fix any of those, so stop
			// and record it where the dashboard will show it — silence with
			// no explanation is the worst outcome here.
			n.Log.Warn("user is unreachable on Discord", "user", userID, "err", sendErr)
			if err := n.Store.SetDMStatus(ctx, userID, false,
				"Discord would not deliver the message — check you are still in the HopReact server and that DMs from server members are enabled"); err != nil {
				return sent, err
			}
			for _, m := range group {
				if err := n.Store.DropNotification(ctx, m.ID, sendErr.Error()); err != nil {
					return sent, err
				}
			}

		default:
			n.Log.Warn("DM failed, will retry", "user", userID, "err", sendErr)
			for _, m := range group {
				if m.Attempts+1 >= maxAttempts {
					if err := n.Store.DropNotification(ctx, m.ID,
						fmt.Sprintf("giving up after %d attempts: %v", m.Attempts+1, sendErr)); err != nil {
						return sent, err
					}
					continue
				}
				if err := n.Store.MarkNotificationFailed(ctx, m.ID, m.Attempts, sendErr.Error()); err != nil {
					return sent, err
				}
			}
		}
	}
	return sent, nil
}

// Run drains on every tick until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			if _, err := n.DrainOnce(ctx, 100); err != nil {
				n.Log.Error("draining notifications failed", "err", err)
			}
		}
	}
}

// compose turns one user's queued notifications into a single Discord
// message: quiet-node alerts first, then battery alerts with their charts,
// then any "battery alerts are now on" notice, and the link once at the end.
func (n *Notifier) compose(ctx context.Context, userID int64, group []store.Notification) discord.Message {
	var quiet []store.Notification
	var batteries []poller.BatteryPayload
	var enabled []poller.BatteryEnabledPayload
	for _, m := range group {
		switch m.Kind {
		case poller.KindBattery:
			if p, ok := decodeBattery(m.Payload); ok {
				batteries = append(batteries, p)
			}
		case poller.KindBatteryEnabled:
			if p, ok := decodeBatteryEnabled(m.Payload); ok {
				enabled = append(enabled, p)
			}
		default:
			quiet = append(quiet, m)
		}
	}
	var msg discord.Message
	var parts []string
	if len(quiet) > 0 {
		if t := n.render(quiet); t != "" {
			parts = append(parts, t)
		}
	}
	if len(batteries) > 0 {
		t, embeds, files := n.batterySection(ctx, userID, batteries, n.now())
		if t != "" {
			parts = append(parts, strings.TrimRight(t, "\n"))
		}
		msg.Embeds, msg.Files = embeds, files
	}
	if t := batteryEnabledSection(enabled); t != "" {
		parts = append(parts, strings.TrimRight(t, "\n"))
	}
	link := ""
	if n.BaseURL != "" {
		link = fmt.Sprintf("\n\n%s/ — manage your alerts", strings.TrimRight(n.BaseURL, "/"))
	}
	msg.Content = fitContent(strings.Join(parts, "\n\n"), link)
	return msg
}

// maxContent is Discord's limit on a message's text. Past it Discord refuses
// the whole message, which would drop every alert in it.
const maxContent = 2000

// fitContent cuts body at a line break so body plus tail fits Discord's
// limit, saying how many lines were left out. The tail (the link) always
// survives, since it is where the rest can be seen.
func fitContent(body, tail string) string {
	if utf8.RuneCountInString(body)+utf8.RuneCountInString(tail) <= maxContent {
		return body + tail
	}
	lines := strings.Split(body, "\n")
	for n := len(lines) - 1; n > 0; n-- {
		more := fmt.Sprintf("\n…and %d more lines, see the site.", len(lines)-n)
		cut := strings.Join(lines[:n], "\n") + more
		if utf8.RuneCountInString(cut)+utf8.RuneCountInString(tail) <= maxContent {
			return cut + tail
		}
	}
	runes := []rune(body)
	keep := maxContent - utf8.RuneCountInString(tail) - 1
	if keep < 0 {
		keep = 0
	}
	return string(runes[:min(keep, len(runes))]) + "…" + tail
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now().UTC()
	}
	return time.Now().UTC()
}

// render turns one user's queued quiet-node transitions into text.
func (n *Notifier) render(group []store.Notification) string {
	type item struct {
		p poller.AlertPayload
	}
	var down, back []item
	for _, m := range group {
		var p poller.AlertPayload
		if err := json.Unmarshal([]byte(m.Payload), &p); err != nil {
			continue
		}
		if p.Kind == "recovered" {
			back = append(back, item{p})
		} else {
			down = append(down, item{p})
		}
	}
	sortItems := func(xs []item) {
		sort.Slice(xs, func(i, j int) bool { return xs[i].p.TargetName < xs[j].p.TargetName })
	}
	sortItems(down)
	sortItems(back)

	var b strings.Builder
	if len(down) > 0 {
		if len(down) == 1 {
			b.WriteString("🔴 **One of your nodes has gone quiet**\n")
		} else {
			fmt.Fprintf(&b, "🔴 **%d of your nodes have gone quiet**\n", len(down))
		}
		for _, it := range down {
			b.WriteString(line(it.p))
		}
	}
	if len(back) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if len(back) == 1 {
			b.WriteString("🟢 **Back online**\n")
		} else {
			fmt.Fprintf(&b, "🟢 **%d nodes are back online**\n", len(back))
		}
		for _, it := range back {
			b.WriteString(line(it.p))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// line renders one watch. A watch whose rules all tripped in the same poll
// gets one bullet with its reasons nested underneath, rather than one bullet
// per rule — otherwise setting up careful rules would be punished with more
// noise instead of better information.
func line(p poller.AlertPayload) string {
	name := p.TargetName
	if strings.TrimSpace(name) == "" {
		name = shortKey(p.TargetKey)
	}
	kind := "repeater"
	if p.TargetKind == "observer" {
		kind = "observer"
	}
	if p.Kind == "recovered" {
		if len(p.Rules) == 1 && strings.TrimSpace(p.Rules[0].Label) != "" {
			return fmt.Sprintf("• **%s** (%s) — rule **%s** is happy again\n",
				name, kind, p.Rules[0].Label)
		}
		return fmt.Sprintf("• **%s** (%s) — seen again\n", name, kind)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "• **%s** (%s)\n", name, kind)
	for _, r := range p.Rules {
		// Name the rule that actually tripped. A node can carry several with
		// different thresholds watching different traffic, so "it went quiet"
		// on its own doesn't say what to go and look at.
		label := r.Label
		if strings.TrimSpace(label) == "" {
			label = "unnamed rule"
		}
		if r.LastSeenUnix == 0 {
			fmt.Fprintf(&b, "    ◦ rule **%s** — nothing seen at all (threshold %dh)\n",
				label, r.ThresholdHours)
			continue
		}
		last := time.Unix(r.LastSeenUnix, 0).UTC()
		fmt.Fprintf(&b, "    ◦ rule **%s** — nothing for %dh, last seen %s\n",
			label, r.ThresholdHours, last.Format("2006-01-02 15:04 UTC"))
	}
	return b.String()
}

func shortKey(k string) string {
	if len(k) <= 12 {
		return k
	}
	return k[:12] + "…"
}
