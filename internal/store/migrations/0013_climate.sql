-- Past years' hourly weather per 0.1° grid square, for the battery outlook,
-- which runs a battery through what the coming weeks have been like before.
-- Like weather_hours it is keyed by grid square, never by repeater.
CREATE TABLE climate_hours (
  cell      TEXT    NOT NULL,
  at        INTEGER NOT NULL, -- end of the hour, unix seconds
  temp_c    REAL    NOT NULL,
  cloud_pct REAL    NOT NULL,
  sun_wm2   REAL    NOT NULL,
  PRIMARY KEY (cell, at)
) WITHOUT ROWID;

-- Which stretch of each year's archive is stored for a square.
CREATE TABLE climate_coverage (
  cell    TEXT    NOT NULL,
  year    INTEGER NOT NULL,
  from_at INTEGER NOT NULL,
  to_at   INTEGER NOT NULL,
  PRIMARY KEY (cell, year)
);
