package api

import (
	"path/filepath"
	"testing"
	"time"
)

func TestPruneRuns(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "ego.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	old, err := store.CreateRun(runSpecSummaryDTO{Approach: "online"})
	if err != nil {
		t.Fatal(err)
	}
	recent, err := store.CreateRun(runSpecSummaryDTO{Approach: "online"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{old.RunID, recent.RunID} {
		if err := store.InsertRunResults(id, []runResultRowDTO{{ResultID: newRandomID("res"), RunID: id, EvaluatorName: "m", Status: "passed", CreatedAt: nowRFC3339()}}); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-91 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := store.db.Exec("UPDATE runs SET created_at = ? WHERE run_id = ?", long, old.RunID); err != nil {
		t.Fatal(err)
	}
	n, err := store.PruneRuns(time.Now().Add(-DefaultRunsRetention))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	for id, want := range map[string]int{old.RunID: 0, recent.RunID: 1} {
		rows, err := store.GetRunResults(id)
		if err != nil || len(rows) != want {
			t.Errorf("results of %s: %d, %v; want %d", id, len(rows), err, want)
		}
		if _, ok, err := store.GetRun(id); err != nil || ok != (want == 1) {
			t.Errorf("run %s present %v, %v", id, ok, err)
		}
	}
}
