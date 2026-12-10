package main

import (
	"context"
	"fmt"
	"io"

	"conduit/internal/searchdb"
	"conduit/internal/sessions"
)

// purgeMemberConversations deletes member id's sessions and messages
// (multi-user phase 2, `member remove --purge`). The search.db mirror is
// purged first and again after the gateway database, so an interruption
// at any point leaves nothing searchable that a rerun cannot find: the
// gateway database, which lists the sessions, goes in one transaction.
func purgeMemberConversations(ctx context.Context, out io.Writer, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	searchDB := openSearchIndex(env)
	if searchDB != nil {
		defer searchDB.Close()
	}
	keys, err := sessions.ListPrincipalSessionKeys(ctx, db, id)
	if err != nil {
		return err
	}
	indexed, err := searchdb.PurgeSessionMessages(ctx, searchDB, keys)
	if err != nil {
		return err
	}
	res, err := sessions.PurgePrincipalSessions(ctx, db, id)
	if err != nil {
		return err
	}
	more, err := searchdb.PurgeSessionMessages(ctx, searchDB, res.SessionKeys)
	if err != nil {
		return err
	}
	indexed += more
	fmt.Fprintf(out, "Deleted %d conversation(s) with %d message(s) (%d session surface(s), %d dead-lettered message(s)); search index rows: %d.\n",
		res.Sessions, res.Messages, res.Surfaces, res.DLQ, indexed)
	return nil
}
