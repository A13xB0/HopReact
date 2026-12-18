// Package config is HopReact's single source of runtime configuration: one
// YAML file, resolved from (in order) an explicit -config flag, the
// HOPREACT_CONFIG environment variable, or the default path "config.yaml".
// Everything else — the CoreScope instance to watch, Discord credentials,
// poll cadence, and the safety rails on alerting — lives in that one file
// rather than being spread across environment variables.
//
// A config file at an explicitly-requested path (flag or env) that doesn't
// exist is a fatal error: the operator pointed somewhere on purpose, and a
// silent fallback would hide a typo. Missing only at the bare default path
// is not — that's the shape of a fresh checkout, so Load reports it and
// carries on with built-in defaults.
package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// EnvVar is the only environment variable HopReact reads. Everything else
// is in the file it points at.
const EnvVar = "HOPREACT_CONFIG"

// DefaultPath is where Load looks when neither the flag nor EnvVar is set.
const DefaultPath = "config.yaml"

// MinPollInterval floors poll.interval. Polling someone else's public API
// harder than this achieves nothing — the minimum alert threshold is an
// hour — and would just be rude.
const MinPollInterval = time.Minute

// MinThresholdHours is the smallest alert threshold a user may choose, and
// is a product decision rather than a technical limit: below an hour, normal
// mesh quiet periods start producing alerts that aren't real.
const MinThresholdHours = 1

// Config is the full YAML schema. Every field has a built-in default (see
// Default), so a config.yaml only needs the values it actually changes.
type Config struct {
	// DataDir holds the SQLite database. The directory itself must be
	// writable, not just the file: SQLite writes -wal and -shm sidecars
	// alongside it.
	DataDir string `yaml:"data_dir"`

	Site      SiteConfig      `yaml:"site"`
	HTTP      HTTPConfig      `yaml:"http"`
	CoreScope CoreScopeConfig `yaml:"corescope"`
	Discord   DiscordConfig   `yaml:"discord"`
	OIDC      OIDCConfig      `yaml:"oidc"`
	Poll      PollConfig      `yaml:"poll"`
	Alerts    AlertsConfig    `yaml:"alerts"`
	Status    StatusConfig    `yaml:"status"`
	Battery   BatteryConfig   `yaml:"battery"`
}

// StatusConfig drives the public status board. It needs no sign-in, so
// everything it shows is a deliberate choice rather than a default.
type StatusConfig struct {
	// Enabled publishes /status. Off by default: an operator should decide to
	// put their mesh on a public page, not discover they already have.
	Enabled bool `yaml:"enabled"`
	// GeoJSONPath restricts the board to repeaters inside a region. Empty
	// lists every repeater the feed carries — which on a bridged mesh can be
	// mostly other people's, so a region is usually what you want.
	GeoJSONPath string `yaml:"geojson_path"`
	// RegionName overrides the name found in the GeoJSON.
	RegionName string `yaml:"region_name"`
	// Title heads the page.
	Title string `yaml:"title"`

	// The escalation ladder, in hours of silence. A repeater is judged on the
	// most recent thing seen of it — an advert OR ordinary traffic — so
	// either one arriving puts it back to green.
	//
	// QuietHours is worth a look, ConcernHours is worth asking about, and
	// AlarmHours means it has almost certainly stopped.
	QuietHours   int `yaml:"quiet_hours"`
	ConcernHours int `yaml:"concern_hours"`
	AlarmHours   int `yaml:"alarm_hours"`

	// RecentHours and RecentLimit control the "recently changed" strip.
	RecentHours int `yaml:"recent_hours"`
	RecentLimit int `yaml:"recent_limit"`

	// StaleAfterDays drops anything not seen for this long from the board
	// entirely, rather than showing a permanent red for a node nobody expects
	// back. A status page is for things that are supposed to be working.
	//
	// Seven days matches CoreScope's own node retention, so a repeater
	// disappears from here at about the point it disappears upstream. Its
	// observer retention is 14 days, so an observer may linger a little
	// longer there than here — which is the right way round: better to drop
	// it from the board early than to keep a tombstone.
	StaleAfterDays int `yaml:"stale_after_days"`

	// CoreBridgeScore and CoreTrafficShare mark a repeater as backbone.
	// Either one qualifies, because they measure different things: traffic
	// share is how much of the mesh's traffic actually goes through a node,
	// while bridge score is betweenness centrality — how many shortest paths
	// between other pairs of nodes run through it. A quiet chokepoint scores
	// low on the first and high on the second, and losing it still splits the
	// mesh in two.
	//
	// Defaults follow CoreScope's own labelling, where bridge >= 0.2 reads
	// "Important" and traffic share >= 0.3 reads "Moderate". On the live mesh
	// that picks 14 of 71 Scottish repeaters, which is about the right size
	// for a backbone list.
	CoreBridgeScore  float64 `yaml:"core_bridge_score"`
	CoreTrafficShare float64 `yaml:"core_traffic_share"`
	// CoreKeys names repeaters that count as backbone whatever they score.
	// The scores describe the mesh as it is; an operator knows things it
	// doesn't — a hilltop site everything will depend on once the next few
	// nodes appear, or one that is quiet today because its neighbours are
	// down. Matched as a case-insensitive prefix, so a short hash is enough.
	CoreKeys []string `yaml:"core_keys"`
	// CoreGraceDays keeps a repeater in the backbone group for this long
	// after its scores stop qualifying.
	//
	// Without it the classification is backwards. CoreScope's scores run over
	// a rolling window of recent packets, so a repeater that dies stops
	// scoring within about a day — meaning a core repeater going down would
	// demote itself out of the critical group, and the board would downgrade
	// the outage at exactly the moment it mattered most.
	CoreGraceDays int `yaml:"core_grace_days"`

	// Services are the dependencies HopReact cannot infer from packets: the
	// MQTT broker observers report through, and whatever runs beside it.
	Services []ServiceCheck `yaml:"services"`
	// MQTTWindowMinutes decides the derived "MQTT ingest" row: if no observer
	// has checked in within this long, the broker is almost certainly down.
	//
	// This is measured rather than probed on purpose. A TCP connect only
	// proves a socket is listening; observers still reporting proves the
	// whole ingest path works — broker, auth, and the ingestor behind it. It
	// also works when the broker is firewalled away from this host, which is
	// the normal arrangement. 0 disables the row.
	MQTTWindowMinutes int `yaml:"mqtt_window_minutes"`

	// ServiceInterval is how often those are probed. Results are cached, so a
	// public page never becomes a request amplifier.
	ServiceInterval time.Duration `yaml:"service_interval"`
}

// ServiceCheck is one dependency shown on the board.
type ServiceCheck struct {
	Name string `yaml:"name"`
	// Kind is "http" (the default) or "tcp".
	Kind string `yaml:"kind"`
	// Target is a URL for http, or host:port for tcp.
	Target string `yaml:"target"`
	// Note explains what it does, shown on hover.
	Note string `yaml:"note"`
}

type SiteConfig struct {
	// BaseURL is the public origin. It builds the OAuth redirect URI and
	// every link in a Discord message, so it has to match the redirect URI
	// registered with Discord exactly. Whether it's https also decides
	// whether the session cookie is issued Secure — see internal/auth.
	BaseURL string `yaml:"base_url"`
	Name    string `yaml:"name"`
	// PrivacyPolicyURL is linked from the footer and from alerts. Empty
	// hides the link rather than rendering a dead one.
	PrivacyPolicyURL string `yaml:"privacy_policy_url"`
}

type HTTPConfig struct {
	Listen string `yaml:"listen"`
}

type CoreScopeConfig struct {
	// APIURL is the CoreScope instance to watch — public and
	// unauthenticated, the same instance HopReach reads.
	APIURL                string `yaml:"api_url"`
	RequestTimeoutSeconds int    `yaml:"request_timeout_seconds"`
}

type DiscordConfig struct {
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// BotToken sends the DMs, so unlike a user's OAuth token it has to
	// outlive any session.
	BotToken string `yaml:"bot_token"`
	// GuildID is HopReact's own Discord server. Sign-in adds the user to it
	// (OAuth scope guilds.join) because Discord will not let a bot DM
	// someone it shares no server with — which is also why leaving that
	// server silently disables a user's alerts, and why membership is
	// re-checked rather than assumed.
	GuildID string `yaml:"guild_id"`
	// OperatorUserID receives HopReact's own health messages: failed polls
	// and the alert breaker tripping. Empty means those go only to the log.
	OperatorUserID string `yaml:"operator_user_id"`
}

// OIDCConfig adds a second way to sign in, beside Discord: an OpenID
// Connect provider, for a network with one login across its sites.
// The provider must return the person's Discord account id as the
// discord_id claim (scope "discord"): HopReact still keys users by it, and
// the bot from the discord: block still sends the DMs.
type OIDCConfig struct {
	// Issuer is the provider's https base URL; empty turns this off.
	Issuer       string `yaml:"issuer"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// Name is shown on the button: "Sign in with <name>".
	Name string `yaml:"name"`
	// Only makes the provider the one way in: the Discord button goes and
	// /auth/login goes to the provider. The bot from the discord: block
	// still sends the DMs, so people must still end up in its server: see
	// RejoinURL.
	Only bool `yaml:"only"`
	// RejoinURL is the provider's page that links Discord again with the
	// guilds.join permission, so this app's bot can add the person to the
	// server. Someone signing in through the provider who is not in the
	// server is sent there, and the "Rejoin" button points there.
	RejoinURL string `yaml:"rejoin_url"`
}

// OIDCConfigured reports whether sign-in goes through the OIDC provider.
func (c Config) OIDCConfigured() bool { return strings.TrimSpace(c.OIDC.Issuer) != "" }

type PollConfig struct {
	Interval time.Duration `yaml:"interval"`

	// The rest of this struct exists so an upstream failure can never be
	// mistaken for "every node went offline at once". See internal/alert.

	// MinNodes: a poll returning fewer nodes than this is disbelieved
	// rather than acted on. The real feed carries hundreds.
	MinNodes int `yaml:"min_nodes"`
	// MinNodeFraction: ...and likewise below this share of the largest
	// recent poll, which catches partial responses that still clear
	// MinNodes.
	MinNodeFraction float64 `yaml:"min_node_fraction"`
	// MaxPollsWithoutAdvance: a full, well-formed node list can still be
	// frozen if CoreScope's own upstream died. If no node's last_seen
	// advances for this many consecutive polls, treat the data as stale and
	// don't evaluate. A mesh going completely silent looks identical from
	// here, and being wrong in that direction is much cheaper.
	MaxPollsWithoutAdvance int `yaml:"max_polls_without_advance"`

	// PacketLimit is how many packets each poll reads for per-type evidence.
	// The mesh runs about five packets a minute, so the default covers a
	// couple of hours — enough overlap that a few missed polls lose nothing,
	// and one request regardless of how many nodes are being watched.
	PacketLimit int `yaml:"packet_limit"`

	// BackfillHours is how much history to read once, on first run, so the
	// per-type view has something to show immediately rather than reading
	// "never" against everything for its first day. CoreScope does the
	// windowing, so this costs a single request. 0 disables it.
	BackfillHours int `yaml:"backfill_hours"`
}

type AlertsConfig struct {
	// ConfirmPolls is how many consecutive polls a watch must stay over its
	// threshold before it alerts — the guard against a node sitting right
	// on the boundary and emitting a stream of down/up messages.
	ConfirmPolls int `yaml:"confirm_polls"`
	// MaxNewAlertsPerPoll / MaxNewAlertFraction bound how many watches may
	// enter the alerting state in one poll before the breaker trips,
	// freezes the state machine and tells only the operator. Whichever
	// limit is hit first wins. This is the backstop for the upstream
	// failure nobody predicted.
	MaxNewAlertsPerPoll int     `yaml:"max_new_alerts_per_poll"`
	MaxNewAlertFraction float64 `yaml:"max_new_alert_fraction"`
	// MaxWatchesPerUser caps how many watches one account may hold.
	MaxWatchesPerUser int `yaml:"max_watches_per_user"`
}

// BatteryConfig controls low battery alerts. Off by default: it reads
// battery readings CoreScope only has when observers poll repeaters for them,
// and it adds a rule to people's watches, which an operator should choose.
type BatteryConfig struct {
	Enabled bool `yaml:"enabled"`
	// CheckEvery is how often battery readings are fetched. Readings arrive
	// about every one to two hours, so polling faster only repeats them.
	CheckEvery time.Duration `yaml:"check_every"`
	// ConfirmReadings is how many NEW readings in a row must agree before a
	// level changes, so one odd reading never sends a message.
	ConfirmReadings int `yaml:"confirm_readings"`
	// RecoverMarginMV is how far back above a level a battery must climb to
	// clear it, so a cell sitting on the line doesn't flap.
	RecoverMarginMV int `yaml:"recover_margin_mv"`
	// LowMV and CriticalMV are the site's levels. 0 follows CoreScope's
	// thresholds. People can set their own per watch.
	LowMV      int `yaml:"low_mv"`
	CriticalMV int `yaml:"critical_mv"`
	// OverchargeMV is the default level for the overcharge alert, which is
	// off on every watch until its owner turns it on.
	OverchargeMV int `yaml:"overcharge_mv"`
	// Timezone decides where one day ends when finding each night's lowest
	// reading, and the days named in messages ("critical by Sunday").
	Timezone string `yaml:"timezone"`
	// Weather adds sunshine, cloud and temperature from Open-Meteo to the
	// battery analysis page, and the week's forecast to low and critical
	// alerts. Positions are rounded to 0.1° before they are sent. Sunrise,
	// sunset and twilight are worked out locally and need no switch.
	Weather bool `yaml:"weather"`
	// WeatherURL is Open-Meteo's address, changeable for a self-hosted copy,
	// and WeatherArchiveURL its historical archive, which the 3-month
	// outlook replays past winters from.
	WeatherURL        string `yaml:"weather_url"`
	WeatherArchiveURL string `yaml:"weather_archive_url"`
}

// Location is the battery timezone, falling back to UTC if it can't be
// loaded (Validate has already refused a bad name when alerts are on).
func (b BatteryConfig) Location() *time.Location {
	if loc, err := time.LoadLocation(b.Timezone); err == nil && b.Timezone != "" {
		return loc
	}
	return time.UTC
}

// Battery level limits, shared by config validation and the watch page form.
const (
	MinBatteryMV = 2500
	MaxBatteryMV = 4500
	// CoreScope's default thresholds, which a level left at 0 follows unless
	// CoreScope is configured otherwise.
	coreScopeLowMV      = 3300
	coreScopeCriticalMV = 3000
)

// Default returns the built-in configuration. config.example.yaml documents
// these same values; keep the two in step.
func Default() Config {
	return Config{
		DataDir: "./data",
		Site: SiteConfig{
			BaseURL:          "http://localhost:8080",
			Name:             "HopReact",
			PrivacyPolicyURL: "",
		},
		HTTP: HTTPConfig{Listen: ":8080"},
		CoreScope: CoreScopeConfig{
			APIURL:                "https://scotmesh-corescope.mm7roq.compute.oarc.uk",
			RequestTimeoutSeconds: 30,
		},
		Poll: PollConfig{
			Interval:               5 * time.Minute,
			MinNodes:               100,
			MinNodeFraction:        0.5,
			MaxPollsWithoutAdvance: 2,
			PacketLimit:            600,
			BackfillHours:          24,
		},
		Status: StatusConfig{
			Enabled:           false,
			Title:             "Repeater status",
			QuietHours:        12,
			ConcernHours:      24,
			AlarmHours:        36,
			RecentHours:       24,
			RecentLimit:       10,
			StaleAfterDays:    7,
			CoreGraceDays:     7,
			CoreBridgeScore:   0.2,
			CoreTrafficShare:  0.3,
			ServiceInterval:   time.Minute,
			MQTTWindowMinutes: 15,
		},
		Alerts: AlertsConfig{
			ConfirmPolls:        2,
			MaxNewAlertsPerPoll: 10,
			MaxNewAlertFraction: 0.25,
			MaxWatchesPerUser:   50,
		},
		Battery: BatteryConfig{
			Enabled:           false,
			CheckEvery:        30 * time.Minute,
			ConfirmReadings:   2,
			RecoverMarginMV:   100,
			OverchargeMV:      4250,
			Timezone:          "Europe/London",
			WeatherURL:        "https://api.open-meteo.com",
			WeatherArchiveURL: "https://archive-api.open-meteo.com",
		},
	}
}

// resolvePath reports the config path and whether it was asked for
// explicitly, which is what lets Load distinguish an operator's typo from a
// fresh checkout.
func resolvePath(flagVal string) (path string, explicit bool) {
	if flagVal != "" {
		return flagVal, true
	}
	if v := os.Getenv(EnvVar); v != "" {
		return v, true
	}
	return DefaultPath, false
}

// Load reads, parses and validates the configuration, returning it along
// with the path it came from (worth logging — "which config is this process
// actually using" is the first question during any incident).
//
// Defaults are the starting point and YAML is unmarshalled on top, so an
// absent key keeps its default rather than becoming a zero value, and there
// is no separate merge step to keep in sync.
func Load(flagVal string) (Config, string, error) {
	path, explicit := resolvePath(flagVal)

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit {
			fmt.Printf("config: no config file at %q, using built-in defaults\n", path)
			cfg := Default()
			if err := cfg.Validate(); err != nil {
				return Config{}, path, fmt.Errorf("config: built-in defaults: %w", err)
			}
			return cfg, path, nil
		}
		return Config{}, path, fmt.Errorf("config: reading %s: %w", path, err)
	}

	cfg := Default()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, path, fmt.Errorf("config: parsing %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, path, fmt.Errorf("config: %s: %w", path, err)
	}
	return cfg, path, nil
}

// Validate catches the mistakes that would otherwise fail confusingly later
// — at the first poll, or worse, at the first attempt to send an alert.
//
// It deliberately does NOT require the Discord credentials: they're empty in
// the shipped defaults, and a run without them is a legitimate way to bring
// the service up and look around before wiring Discord in. Whether Discord
// is usable is reported by DiscordConfigured instead, so the UI can say so
// plainly rather than the process refusing to boot.
func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	if strings.TrimSpace(c.Site.BaseURL) == "" {
		return fmt.Errorf("site.base_url must not be empty")
	}
	if !strings.HasPrefix(c.Site.BaseURL, "http://") && !strings.HasPrefix(c.Site.BaseURL, "https://") {
		return fmt.Errorf("site.base_url must start with http:// or https://, got %q", c.Site.BaseURL)
	}
	if strings.HasSuffix(c.Site.BaseURL, "/") {
		return fmt.Errorf("site.base_url must not end with a trailing slash, got %q", c.Site.BaseURL)
	}
	if c.OIDCConfigured() {
		u, err := url.Parse(c.OIDC.Issuer)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(c.OIDC.Issuer, "/") {
			return fmt.Errorf("oidc.issuer must be an https URL with no trailing slash, credentials, query or fragment")
		}
		if c.OIDC.ClientID == "" || c.OIDC.ClientSecret == "" {
			return fmt.Errorf("oidc needs client_id and client_secret")
		}
		if c.OIDC.RejoinURL != "" && !strings.HasPrefix(c.OIDC.RejoinURL, "https://") {
			return fmt.Errorf("oidc.rejoin_url must be an https URL")
		}
		if c.OIDC.Only && c.OIDC.RejoinURL == "" {
			return fmt.Errorf("oidc.only needs oidc.rejoin_url, or nobody could get back into the Discord server")
		}
	}
	if strings.TrimSpace(c.HTTP.Listen) == "" {
		return fmt.Errorf("http.listen must not be empty")
	}
	if strings.TrimSpace(c.CoreScope.APIURL) == "" {
		return fmt.Errorf("corescope.api_url must not be empty")
	}
	if c.CoreScope.RequestTimeoutSeconds <= 0 {
		return fmt.Errorf("corescope.request_timeout_seconds must be positive, got %d", c.CoreScope.RequestTimeoutSeconds)
	}
	if c.Poll.Interval < MinPollInterval {
		return fmt.Errorf("poll.interval must be at least %s, got %s", MinPollInterval, c.Poll.Interval)
	}
	if c.Poll.MinNodes < 0 {
		return fmt.Errorf("poll.min_nodes must not be negative, got %d", c.Poll.MinNodes)
	}
	if c.Poll.MinNodeFraction < 0 || c.Poll.MinNodeFraction > 1 {
		return fmt.Errorf("poll.min_node_fraction must be between 0 and 1, got %v", c.Poll.MinNodeFraction)
	}
	if c.Poll.MaxPollsWithoutAdvance < 1 {
		return fmt.Errorf("poll.max_polls_without_advance must be at least 1, got %d", c.Poll.MaxPollsWithoutAdvance)
	}
	if c.Poll.PacketLimit < 0 || c.Poll.PacketLimit > 10000 {
		return fmt.Errorf("poll.packet_limit must be between 0 and 10000, got %d", c.Poll.PacketLimit)
	}
	if c.Poll.BackfillHours < 0 || c.Poll.BackfillHours > 168 {
		return fmt.Errorf("poll.backfill_hours must be between 0 and 168, got %d", c.Poll.BackfillHours)
	}
	if c.Status.Enabled {
		if c.Status.QuietHours < 1 {
			return fmt.Errorf("status.quiet_hours must be at least 1, got %d", c.Status.QuietHours)
		}
		// Each tier has to be reachable, or a colour on the board is dead code.
		if c.Status.ConcernHours <= c.Status.QuietHours {
			return fmt.Errorf("status.concern_hours (%d) must be greater than status.quiet_hours (%d)",
				c.Status.ConcernHours, c.Status.QuietHours)
		}
		if c.Status.AlarmHours <= c.Status.ConcernHours {
			return fmt.Errorf("status.alarm_hours (%d) must be greater than status.concern_hours (%d)",
				c.Status.AlarmHours, c.Status.ConcernHours)
		}
		if c.Status.RecentHours < 1 {
			return fmt.Errorf("status.recent_hours must be at least 1, got %d", c.Status.RecentHours)
		}
		if c.Status.CoreGraceDays < 0 {
			return fmt.Errorf("status.core_grace_days must not be negative")
		}
		if c.Status.StaleAfterDays < 0 {
			return fmt.Errorf("status.stale_after_days must not be negative (0 disables the cutoff)")
		}
		if c.Status.RecentLimit < 0 {
			return fmt.Errorf("status.recent_limit must not be negative")
		}
		if c.Status.ServiceInterval > 0 && c.Status.ServiceInterval < 30*time.Second {
			return fmt.Errorf("status.service_interval must be at least 30s, got %s", c.Status.ServiceInterval)
		}
		for i, sc := range c.Status.Services {
			if sc.Name == "" || sc.Target == "" {
				return fmt.Errorf("status.services[%d] needs a name and a target", i)
			}
			switch sc.Kind {
			case "", "http", "tcp":
			default:
				return fmt.Errorf("status.services[%d].kind must be http or tcp, got %q", i, sc.Kind)
			}
		}
	}
	if c.Alerts.ConfirmPolls < 1 {
		return fmt.Errorf("alerts.confirm_polls must be at least 1, got %d", c.Alerts.ConfirmPolls)
	}
	if c.Alerts.MaxNewAlertsPerPoll < 1 {
		return fmt.Errorf("alerts.max_new_alerts_per_poll must be at least 1, got %d", c.Alerts.MaxNewAlertsPerPoll)
	}
	if c.Alerts.MaxNewAlertFraction <= 0 || c.Alerts.MaxNewAlertFraction > 1 {
		return fmt.Errorf("alerts.max_new_alert_fraction must be between 0 (exclusive) and 1, got %v", c.Alerts.MaxNewAlertFraction)
	}
	if c.Alerts.MaxWatchesPerUser < 1 {
		return fmt.Errorf("alerts.max_watches_per_user must be at least 1, got %d", c.Alerts.MaxWatchesPerUser)
	}
	return c.Battery.validate()
}

func (b BatteryConfig) validate() error {
	if !b.Enabled {
		return nil
	}
	if b.CheckEvery < MinPollInterval {
		return fmt.Errorf("battery.check_every must be at least %s, got %s", MinPollInterval, b.CheckEvery)
	}
	if b.Weather {
		for name, v := range map[string]string{"weather_url": b.WeatherURL, "weather_archive_url": b.WeatherArchiveURL} {
			if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("battery.%s must be an http(s) URL, got %q", name, v)
			}
		}
	}
	if b.ConfirmReadings < 1 {
		return fmt.Errorf("battery.confirm_readings must be at least 1, got %d", b.ConfirmReadings)
	}
	if b.RecoverMarginMV < 0 || b.RecoverMarginMV > 500 {
		return fmt.Errorf("battery.recover_margin_mv must be between 0 and 500, got %d", b.RecoverMarginMV)
	}
	for _, f := range []struct {
		name string
		mv   int
	}{{"low_mv", b.LowMV}, {"critical_mv", b.CriticalMV}, {"overcharge_mv", b.OverchargeMV}} {
		if f.mv != 0 && (f.mv < MinBatteryMV || f.mv > MaxBatteryMV) {
			return fmt.Errorf("battery.%s must be 0 or between %d and %d, got %d", f.name, MinBatteryMV, MaxBatteryMV, f.mv)
		}
	}
	// A critical level at or above low would mean "critical" fires first and
	// "low" never does, which reads as a typo rather than a choice. A level
	// left at 0 follows CoreScope, judged here at CoreScope's defaults; if
	// CoreScope is set differently the poller logs any inverted levels it
	// meets. Setting both levels here avoids depending on CoreScope at all.
	low, crit := b.LowMV, b.CriticalMV
	if low == 0 {
		low = coreScopeLowMV
	}
	if crit == 0 {
		crit = coreScopeCriticalMV
	}
	if crit >= low {
		return fmt.Errorf("battery.critical_mv (%d) must be below battery.low_mv (%d; 0 means CoreScope's %d)",
			crit, low, coreScopeLowMV)
	}
	if _, err := time.LoadLocation(b.Timezone); err != nil || b.Timezone == "" {
		return fmt.Errorf("battery.timezone %q is not a timezone name like Europe/London", b.Timezone)
	}
	if b.OverchargeMV == 0 {
		return fmt.Errorf("battery.overcharge_mv must be set when battery alerts are enabled")
	}
	if b.OverchargeMV <= low {
		return fmt.Errorf("battery.overcharge_mv (%d) must be above the low level (%d)", b.OverchargeMV, low)
	}
	return nil
}

// DiscordConfigured reports whether there's enough to run the Discord side
// at all. Everything named here is required together: without the guild the
// bot can't be in a server with the user, and without that it cannot DM them
// no matter what else is set.
func (c Config) DiscordConfigured() bool {
	return c.Discord.ClientID != "" &&
		c.Discord.ClientSecret != "" &&
		c.Discord.BotToken != "" &&
		c.Discord.GuildID != ""
}

// RequestTimeout is CoreScope's per-request timeout as a Duration.
func (c Config) RequestTimeout() time.Duration {
	return time.Duration(c.CoreScope.RequestTimeoutSeconds) * time.Second
}
