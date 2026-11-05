package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

const timeFmt = "2006-01-02T15:04:05Z"

type Task struct {
	ID             string
	Type           string
	What           string
	RunAt          time.Time
	Agent          string
	Model          string
	TimeoutSeconds int
	Isolation      string
	Memory         *string
	ParentID       *string
	Status         string
	Cron           *string
	WingID         *string
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	Output         *string
	Error          *string
	RetryCount     int
	MaxRetries     int
	DependsOn      *string
	CWD            string
	PromptName     string
	PromptRevision string
	Principal      string
	RunnerPID      int
	EggConfigYAML  string
}

func (s *Store) CreateTask(t *Task) error {
	if t.Status == "" {
		t.Status = "pending"
	}
	if t.Isolation == "" {
		t.Isolation = "none"
	}
	if t.Type == "" {
		t.Type = "prompt"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("create task %s: %w", t.ID, err)
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the SQLite write lock before reading the dependency graph.
	// A deferred transaction that reads first cannot safely upgrade under contention.
	_, err = tx.Exec(`INSERT INTO tasks (id, type, what, run_at, agent, model, timeout_seconds, isolation, memory, parent_id, status, cron, wing_id, retry_count, max_retries, depends_on, cwd, prompt_name, prompt_revision, principal, runner_pid, egg_config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Type, t.What, t.RunAt.UTC().Format(timeFmt), t.Agent, t.Model, t.TimeoutSeconds, t.Isolation, t.Memory, t.ParentID, t.Status, t.Cron, t.WingID, t.RetryCount, t.MaxRetries, t.DependsOn, t.CWD, t.PromptName, t.PromptRevision, t.Principal, t.RunnerPID, t.EggConfigYAML)
	if err != nil {
		return fmt.Errorf("create task: %w", err)
	}
	if err := validateTaskDependencies(tx, t); err != nil {
		return err
	}
	return tx.Commit()
}

// Unknown dependencies may arrive later; reject the insertion that closes a cycle.
func validateTaskDependencies(tx *sql.Tx, t *Task) error {
	if t.DependsOn == nil {
		return nil
	}
	var roots []string
	// Preserve the existing ListReady diagnostic for malformed stored values.
	if json.Unmarshal([]byte(*t.DependsOn), &roots) != nil {
		return nil
	}
	seen := make(map[string]bool)
	var visit func(string) error
	visit = func(id string) error {
		if id == t.ID {
			return fmt.Errorf("create task %s: dependency cycle through %s", t.ID, id)
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		var deps *string
		err := tx.QueryRow("SELECT depends_on FROM tasks WHERE id = ?", id).Scan(&deps)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("create task %s: load dependency %s: %w", t.ID, id, err)
		}
		if deps != nil {
			var ids []string
			if err := json.Unmarshal([]byte(*deps), &ids); err != nil {
				return fmt.Errorf("create task %s: decode dependencies for task %s: %w", t.ID, id, err)
			}
			for _, dep := range ids {
				if err := visit(dep); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, id := range roots {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetTask(id string) (*Task, error) {
	t := &Task{}
	var runAt, createdAt string
	var startedAt, finishedAt *string
	err := s.db.QueryRow(`SELECT id, type, what, run_at, agent, model, timeout_seconds, isolation, memory, parent_id, status, cron, wing_id,
		created_at, started_at, finished_at, output, error, retry_count, max_retries, depends_on, cwd, prompt_name, prompt_revision, principal, runner_pid, egg_config FROM tasks WHERE id = ?`, id).Scan(
		&t.ID, &t.Type, &t.What, &runAt, &t.Agent, &t.Model, &t.TimeoutSeconds, &t.Isolation, &t.Memory, &t.ParentID, &t.Status, &t.Cron, &t.WingID,
		&createdAt, &startedAt, &finishedAt, &t.Output, &t.Error, &t.RetryCount, &t.MaxRetries, &t.DependsOn, &t.CWD, &t.PromptName, &t.PromptRevision, &t.Principal, &t.RunnerPID, &t.EggConfigYAML)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	t.RunAt = parseTime(runAt)
	t.CreatedAt = parseTime(createdAt)
	t.StartedAt = parseTimePtr(startedAt)
	t.FinishedAt = parseTimePtr(finishedAt)
	return t, nil
}

func (s *Store) ListPending(now time.Time) ([]*Task, error) {
	rows, err := s.db.Query(`SELECT id, type, what, run_at, agent, model, timeout_seconds, isolation, memory, parent_id, status, cron, wing_id,
		created_at, started_at, finished_at, output, error, retry_count, max_retries, depends_on, cwd, prompt_name, prompt_revision, principal, runner_pid, egg_config
		FROM tasks WHERE status = 'pending' AND run_at <= ? ORDER BY run_at`, now.UTC().Format(timeFmt))
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanTasks(rows)
}

func (s *Store) ListRecent(n int) ([]*Task, error) {
	rows, err := s.db.Query(`SELECT id, type, what, run_at, agent, model, timeout_seconds, isolation, memory, parent_id, status, cron, wing_id,
		created_at, started_at, finished_at, output, error, retry_count, max_retries, depends_on, cwd, prompt_name, prompt_revision, principal, runner_pid, egg_config
		FROM tasks ORDER BY created_at DESC LIMIT ?`, n)
	if err != nil {
		return nil, fmt.Errorf("list recent: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanTasks(rows)
}

// ListReady returns pending tasks where all dependencies are done (or have no dependencies).
func (s *Store) ListReady(now time.Time) ([]*Task, error) {
	tasks, err := s.ListPending(now)
	if err != nil {
		return nil, err
	}
	var ready []*Task
	for _, t := range tasks {
		if t.DependsOn == nil {
			ready = append(ready, t)
			continue
		}
		var depIDs []string
		if err := json.Unmarshal([]byte(*t.DependsOn), &depIDs); err != nil {
			return nil, fmt.Errorf("decode dependencies for task %s: %w", t.ID, err)
		}
		allDone := true
		for _, depID := range depIDs {
			dep, err := s.GetTask(depID)
			if err != nil {
				return nil, fmt.Errorf("load dependency %s for task %s: %w", depID, t.ID, err)
			}
			if dep == nil || dep.Status != "done" {
				allDone = false
				break
			}
		}
		if allDone {
			ready = append(ready, t)
		}
	}
	return ready, nil
}

func (s *Store) UpdateTaskStatus(id, status string) error {
	now := time.Now().UTC().Format(timeFmt)
	var col string
	switch status {
	case "running":
		col = "started_at"
	case "done", "failed":
		col = "finished_at"
	default:
		_, err := s.db.Exec("UPDATE tasks SET status = ? WHERE id = ?", status, id)
		return err
	}
	_, err := s.db.Exec(fmt.Sprintf("UPDATE tasks SET status = ?, %s = ? WHERE id = ?", col), status, now, id)
	return err
}

// SetTaskResolved records the runtime choices made by the orchestrator. Tasks
// may be submitted without either field, so the stored values must be updated
// after skill/config precedence has been resolved if API clients are to see
// what actually ran.
func (s *Store) SetTaskResolved(id, agent, isolation string) error {
	_, err := s.db.Exec("UPDATE tasks SET agent = ?, isolation = ? WHERE id = ?", agent, isolation, id)
	return err
}

// SetTaskWhat records the final prompt used to execute a task. Some task
// types, such as queued agent follow-ups, cannot assemble their complete
// prompt until a dependency has finished.
func (s *Store) SetTaskWhat(id, what string) error {
	_, err := s.db.Exec("UPDATE tasks SET what = ? WHERE id = ?", what, id)
	return err
}

func (s *Store) SetTaskOutput(id, output string) error {
	_, err := s.db.Exec("UPDATE tasks SET output = ? WHERE id = ?", output, id)
	return err
}

func (s *Store) SetTaskError(id, errMsg string) error {
	now := time.Now().UTC().Format(timeFmt)
	_, err := s.db.Exec("UPDATE tasks SET error = ?, status = 'failed', finished_at = ? WHERE id = ?", errMsg, now, id)
	return err
}

func (s *Store) ListRecurring() ([]*Task, error) {
	rows, err := s.db.Query(`SELECT id, type, what, run_at, agent, model, timeout_seconds, isolation, memory, parent_id, status, cron, wing_id,
		created_at, started_at, finished_at, output, error, retry_count, max_retries, depends_on, cwd, prompt_name, prompt_revision, principal, runner_pid, egg_config
		FROM tasks WHERE cron IS NOT NULL AND cron != '' ORDER BY run_at`)
	if err != nil {
		return nil, fmt.Errorf("list recurring: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanTasks(rows)
}

func (s *Store) ClearTaskCron(id string) error {
	_, err := s.db.Exec("UPDATE tasks SET cron = NULL WHERE id = ?", id)
	return err
}

func (s *Store) IncrementRetryCount(taskID string) error {
	_, err := s.db.Exec("UPDATE tasks SET retry_count = retry_count + 1 WHERE id = ?", taskID)
	return err
}

func scanTasks(rows *sql.Rows) ([]*Task, error) {
	var tasks []*Task
	for rows.Next() {
		t := &Task{}
		var runAt, createdAt string
		var startedAt, finishedAt *string
		if err := rows.Scan(&t.ID, &t.Type, &t.What, &runAt, &t.Agent, &t.Model, &t.TimeoutSeconds, &t.Isolation, &t.Memory, &t.ParentID,
			&t.Status, &t.Cron, &t.WingID, &createdAt, &startedAt, &finishedAt, &t.Output, &t.Error, &t.RetryCount, &t.MaxRetries, &t.DependsOn, &t.CWD, &t.PromptName, &t.PromptRevision, &t.Principal, &t.RunnerPID, &t.EggConfigYAML); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		t.RunAt = parseTime(runAt)
		t.CreatedAt = parseTime(createdAt)
		t.StartedAt = parseTimePtr(startedAt)
		t.FinishedAt = parseTimePtr(finishedAt)
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func parseTime(s string) time.Time {
	for _, fmt := range []string{timeFmt, "2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.Parse(fmt, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseTimePtr(s *string) *time.Time {
	if s == nil {
		return nil
	}
	t := parseTime(*s)
	if t.IsZero() {
		return nil
	}
	return &t
}
