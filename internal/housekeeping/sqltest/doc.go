// Package sqltest exercises internal/housekeeping against real SQLite
// databases. It is a separate package because it needs the driver, which
// internal/housekeeping itself does not import; it holds tests only.
package sqltest
