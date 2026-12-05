//go:build integration

package main

import (
	"testing"
	"time"
)

// An apply whose commit waits for a synchronous standby that does not exist,
// and whose session another session ends during the wait, as
// pg_terminate_backend does, gets the warning of the server and no answer to
// its commit. It exits with 1, as for a commit whose outcome is not known,
// and each line of standard error is true of it: the note of the warning, the
// error, which says that it is not known whether the changes were made and
// what the warning tells, and the sequence that the apply had moved, which
// stays moved whether or not the commit was made (ADR-0056). The setting is
// one of the whole server, so the test starts a server of its own.
func TestApplyWhoseSessionEndsDuringTheWaitForAStandby(t *testing.T) {
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			srv := base.Start(t, "-c", "synchronous_standby_names=nobody")
			db := srv.Database(t)
			db.Exec(t, sequenceSchema)
			// The session of the apply asks for the wait, which the servers
			// of the tests leave off.
			e := connect(t, db).withOptions("-c synchronous_commit=on")
			dir := writeFiles(t, map[string]string{"billing/fees.csv": sequenceFiles["billing/fees.csv"]})
			dialects := e.dialects(t)
			type result struct {
				code           int
				stdout, stderr string
			}
			done := make(chan result, 1)
			go func() {
				code, stdout, stderr := runTest(t, append([]string{"apply", "--dir", dir}, e.conn...), dialects)
				done <- result{code, stdout, stderr}
			}()
			pid := waitForKortopi(t, db, "wait_event = 'SyncRep'")
			xid := db.Query(t, "SELECT backend_xid FROM pg_stat_activity WHERE pid = "+pid)[0][0]
			db.Exec(t, "SELECT pg_terminate_backend("+pid+")")
			var r result
			select {
			case r = <-done:
			case <-time.After(time.Minute):
				t.Fatal("the apply did not end")
			}
			want := lines(
				"note: the server warned: canceling the wait for synchronous replication and terminating connection due to administrator command "+
					"(detail: The transaction has already committed locally, but might not have been replicated to the standby.)",
				"kortopi: commit the apply: the commit got no answer from the database, so it is not known whether the changes were made, "+
					"although the server warned during the commit that the transaction had committed on it, as it does when its wait for a synchronous standby ends early: "+
					"run kortopi plan to see whether the changes are on that server once the session of the apply has ended its commit there, as a plan does not see the changes before: "+
					"the session is pid "+pid+" in pg_stat_activity, and SELECT pg_xact_status('"+xid+"') on that server tells what became of its transaction: "+
					"committed, aborted, or in progress, unless the server has restarted or failed over since: "+
					"the pid and the ID can then name another session and another transaction, and only a plan tells; "+
					"and check the standbys that synchronous_standby_names names, "+
					"as pg_stat_replication on that server shows them, since a plan does not show what a standby holds (cause: conn closed)",
				"kortopi: whether or not the commit was made, the sequences that the apply had moved before it stay moved, which only skips values: "+
					"billing.fees_id_seq to next value 4",
			)
			if r.code != exitError || r.stderr != want {
				t.Errorf("kortopi apply = %d, stderr\n%s\nwant %d, stderr\n%s", r.code, r.stderr, exitError, want)
			}
			// The server made the commit, as the question that the error
			// names says.
			if got := db.Query(t, "SELECT name FROM billing.fees WHERE id = 3"); len(got) != 1 || got[0][0] != "express" {
				t.Errorf("rows after the apply: %v, want the declared row", got)
			}
			if got := db.Query(t, "SELECT pg_xact_status('"+xid+"')"); got[0][0] != "committed" {
				t.Errorf("pg_xact_status of the transaction = %v, want committed", got)
			}
		})
	}
}
