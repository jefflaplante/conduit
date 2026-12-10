package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"conduit/internal/database"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/shared"
)

// purgeMemberShared removes member id from the household space
// (members/shared/shared.db, phase 3) when it exists: their items, their
// place in audiences, their mutes and relayed messages, in one
// transaction. A running gateway already refuses the removed member.
func purgeMemberShared(ctx context.Context, out io.Writer, membersDir, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	dir := shared.Dir(membersDir)
	if !shared.Exists(dir) {
		return nil
	}
	s, err := shared.Open(dir, database.BuildDSN)
	if err != nil {
		return err
	}
	defer s.Close()
	r, err := s.PurgePrincipal(ctx, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Household space: deleted %d item(s), %d audience entr(ies), %d mute(s), %d relayed message(s).\n",
		r.Items, r.Audiences, r.Mutes, r.Messages)
	return nil
}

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
	fmt.Fprintf(out, "Deleted %d conversation(s) with %d message(s) (%d session surface(s), %d dead-lettered message(s), %d synced thread(s)); search index rows: %d.\n",
		res.Sessions, res.Messages, res.Surfaces, res.DLQ, res.Threads, indexed)
	return nil
}

// removeMemberDir deletes a removed member's directory. A running gateway
// refuses the member as soon as the tombstone is saved and checks again
// under the member's lock before any write, so nothing should recreate it;
// the directory is checked once more after a pause as a guard.
func removeMemberDir(dir string) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("purge %s: %w", dir, err)
		}
		time.Sleep(time.Second)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return nil
		}
	}
	return fmt.Errorf("purge %s: the directory was recreated; stop the gateway and run the purge again", dir)
}
