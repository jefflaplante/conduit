// Package storetest exercises internal/threads against a migrated gateway
// DB. It is a separate package because it needs the SQLite driver, which
// internal/threads itself does not import; it holds tests only.
package storetest
