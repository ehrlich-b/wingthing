package store

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestCreateTaskWithDependsOn(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	deps, _ := json.Marshal([]string{"t-dep-001"})
	depsStr := string(deps)

	task := &Task{
		ID:        "t-with-deps",
		Type:      "prompt",
		What:      "depends on something",
		RunAt:     now,
		Agent:     "claude",
		DependsOn: &depsStr,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := s.GetTask("t-with-deps")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DependsOn == nil {
		t.Fatal("depends_on should not be nil")
	}
	if *got.DependsOn != depsStr {
		t.Errorf("depends_on = %q, want %q", *got.DependsOn, depsStr)
	}
}

func TestListReadyRejectsMalformedDependencies(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	malformed := `{"not":"a task id list"}`
	task := &Task{
		ID: "t-corrupt-deps", What: "must not run", RunAt: now.Add(-time.Minute),
		Agent: "claude", DependsOn: &malformed,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
	ready, err := s.ListReady(now)
	if err == nil || !strings.Contains(err.Error(), task.ID) {
		t.Fatalf("ready=%#v err=%v, want a task-scoped dependency error", ready, err)
	}
}

func TestListReadyNoDeps(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	task := &Task{
		ID:    "t-nodeps",
		Type:  "prompt",
		What:  "no dependencies",
		RunAt: now.Add(-time.Minute),
		Agent: "claude",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create: %v", err)
	}

	ready, err := s.ListReady(now)
	if err != nil {
		t.Fatalf("list ready: %v", err)
	}
	if len(ready) != 1 {
		t.Fatalf("got %d ready, want 1", len(ready))
	}
	if ready[0].ID != "t-nodeps" {
		t.Errorf("ready[0].ID = %q, want t-nodeps", ready[0].ID)
	}
}

func TestListReadyDoneDeps(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Create the dependency task and mark it done
	dep := &Task{
		ID:    "t-dep-done",
		Type:  "prompt",
		What:  "dependency",
		RunAt: now.Add(-2 * time.Minute),
		Agent: "claude",
	}
	if err := s.CreateTask(dep); err != nil {
		t.Fatalf("create dep: %v", err)
	}
	if err := s.UpdateTaskStatus("t-dep-done", "done"); err != nil {
		t.Fatalf("update dep: %v", err)
	}

	// Create a task that depends on the done task
	deps, _ := json.Marshal([]string{"t-dep-done"})
	depsStr := string(deps)
	task := &Task{
		ID:        "t-after-done",
		Type:      "prompt",
		What:      "after done dep",
		RunAt:     now.Add(-time.Minute),
		Agent:     "claude",
		DependsOn: &depsStr,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create: %v", err)
	}

	ready, err := s.ListReady(now)
	if err != nil {
		t.Fatalf("list ready: %v", err)
	}
	if len(ready) != 1 {
		t.Fatalf("got %d ready, want 1", len(ready))
	}
	if ready[0].ID != "t-after-done" {
		t.Errorf("ready[0].ID = %q, want t-after-done", ready[0].ID)
	}
}

func TestListReadyPendingDeps(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Create the dependency task but leave it pending
	dep := &Task{
		ID:    "t-dep-pending",
		Type:  "prompt",
		What:  "still pending",
		RunAt: now.Add(-2 * time.Minute),
		Agent: "claude",
	}
	if err := s.CreateTask(dep); err != nil {
		t.Fatalf("create dep: %v", err)
	}

	// Create a task that depends on the pending task
	deps, _ := json.Marshal([]string{"t-dep-pending"})
	depsStr := string(deps)
	task := &Task{
		ID:        "t-blocked",
		Type:      "prompt",
		What:      "blocked by pending",
		RunAt:     now.Add(-time.Minute),
		Agent:     "claude",
		DependsOn: &depsStr,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create: %v", err)
	}

	ready, err := s.ListReady(now)
	if err != nil {
		t.Fatalf("list ready: %v", err)
	}
	// Only the dep itself should be ready, not the blocked task
	for _, r := range ready {
		if r.ID == "t-blocked" {
			t.Error("t-blocked should not be ready while dependency is pending")
		}
	}
}

func TestListReadyDiamond(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Diamond: C depends on both A and B
	// A is done, B is pending -> C should not be ready
	a := &Task{ID: "t-a", Type: "prompt", What: "a", RunAt: now.Add(-3 * time.Minute), Agent: "claude"}
	b := &Task{ID: "t-b", Type: "prompt", What: "b", RunAt: now.Add(-2 * time.Minute), Agent: "claude"}
	if err := s.CreateTask(a); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(b); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTaskStatus("t-a", "done"); err != nil {
		t.Fatal(err)
	}

	deps, _ := json.Marshal([]string{"t-a", "t-b"})
	depsStr := string(deps)
	c := &Task{
		ID:        "t-c",
		Type:      "prompt",
		What:      "c",
		RunAt:     now.Add(-time.Minute),
		Agent:     "claude",
		DependsOn: &depsStr,
	}
	if err := s.CreateTask(c); err != nil {
		t.Fatal(err)
	}

	ready, err := s.ListReady(now)
	if err != nil {
		t.Fatalf("list ready: %v", err)
	}
	for _, r := range ready {
		if r.ID == "t-c" {
			t.Error("t-c should not be ready while t-b is pending")
		}
	}

	// Now mark B as done, C should become ready
	if err := s.UpdateTaskStatus("t-b", "done"); err != nil {
		t.Fatal(err)
	}
	ready, err = s.ListReady(now)
	if err != nil {
		t.Fatalf("list ready after b done: %v", err)
	}
	found := false
	for _, r := range ready {
		if r.ID == "t-c" {
			found = true
		}
	}
	if !found {
		t.Error("t-c should be ready after both deps are done")
	}
}

func TestDependencyGraphs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nodes  map[string][]string
		reject string
	}{
		{"self", map[string][]string{"a": {"a"}}, "a"},
		{"two-node", map[string][]string{"a": {"b"}, "b": {"a"}}, "b"},
		{"three-node", map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"a"}}, "c"},
		{"repeated-and-unknown", map[string][]string{"a": {"missing", "missing"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openDependencyTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			if err := s.CreateTask(&Task{ID: "unrelated", RunAt: now}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b", "c"} {
				deps, ok := tc.nodes[id]
				if !ok {
					continue
				}
				encoded, _ := json.Marshal(deps)
				value := string(encoded)
				err := s.CreateTask(&Task{ID: id, RunAt: now, DependsOn: &value})
				if id == tc.reject {
					if err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "cycle") {
						t.Fatalf("task %s: got %v, want scoped cycle error", id, err)
					}
				} else if err != nil {
					t.Fatalf("task %s: %v", id, err)
				}
			}
			ready, err := s.ListReady(now)
			if err != nil {
				t.Fatal(err)
			}
			if len(ready) != 1 || ready[0].ID != "unrelated" {
				t.Fatalf("ready = %v, want only unrelated", ready)
			}
		})
	}
}

func TestDependencyValidDiamond(t *testing.T) {
	s := openDependencyTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, n := range []struct {
		id   string
		deps []string
	}{{"root", nil}, {"left", []string{"root"}}, {"right", []string{"root"}}, {"tip", []string{"left", "right", "left"}}} {
		var deps *string
		if n.deps != nil {
			b, _ := json.Marshal(n.deps)
			v := string(b)
			deps = &v
		}
		if err := s.CreateTask(&Task{ID: n.id, RunAt: now, DependsOn: deps}); err != nil {
			t.Fatal(err)
		}
	}
	for _, stage := range []struct {
		want string
		done []string
	}{{"root", nil}, {"left,right", []string{"root"}}, {"tip", []string{"left", "right"}}} {
		for _, id := range stage.done {
			if err := s.UpdateTaskStatus(id, "done"); err != nil {
				t.Fatal(err)
			}
		}
		ready, err := s.ListReady(now)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, task := range ready {
			ids = append(ids, task.ID)
		}
		sort.Strings(ids)
		if got := strings.Join(ids, ","); got != stage.want {
			t.Fatalf("ready = %q, want %q", got, stage.want)
		}
	}
}

func openDependencyTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDependencyCompetingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.CreateTask(&Task{ID: "dependency", RunAt: now}); err != nil {
		t.Fatal(err)
	}
	tx, err := other.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE tasks SET what = 'locked' WHERE id = 'dependency'"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	deps := `["dependency"]`
	go func() { result <- s.CreateTask(&Task{ID: "dependent", RunAt: now, DependsOn: &deps}) }()
	select {
	case err := <-result:
		t.Fatalf("insert completed while writer held lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("insert after competing writer: %v", err)
	}
	ready, err := s.ListReady(now)
	if err != nil || len(ready) != 1 || ready[0].ID != "dependency" {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
}
