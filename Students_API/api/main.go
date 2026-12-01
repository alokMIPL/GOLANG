package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// ---------- constants & config ----------

const (
	maxBodyBytes = 1 << 20 // 1 MiB
	maxTitleLen  = 200
	maxDescLen   = 2000
	defaultLimit = 50
	maxLimit     = 200
	defaultPrio  = "medium"
)

var (
	errNotFound = errors.New("task not found")

	validPriorities = map[string]bool{"low": true, "medium": true, "high": true}

	// Whitelist of sortable columns -> SQL expression (never interpolate user input directly).
	sortColumns = map[string]string{
		"id":         "id",
		"title":      "title COLLATE NOCASE",
		"created_at": "created_at",
		"updated_at": "updated_at",
		"due_at":     "due_at",
		"priority":   "CASE priority WHEN 'high' THEN 3 WHEN 'medium' THEN 2 ELSE 1 END",
	}
)

type config struct {
	DBPath     string
	Addr       string
	CORSOrigin string
}

func loadConfig() config {
	return config{
		DBPath:     getenv("DB_PATH", "tasks.db"),
		Addr:       getenv("ADDR", ":8080"),
		CORSOrigin: os.Getenv("CORS_ORIGIN"), // empty = CORS disabled
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ---------- model ----------

type Task struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Done        bool   `json:"done"`
	Priority    string `json:"priority"`
	DueAt       *int64 `json:"due_at,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	CompletedAt *int64 `json:"completed_at,omitempty"`
}

type Stats struct {
	Total      int            `json:"total"`
	Done       int            `json:"done"`
	Pending    int            `json:"pending"`
	Overdue    int            `json:"overdue"`
	ByPriority map[string]int `json:"by_priority"`
}

type listFilter struct {
	Done      *bool
	Priority  string
	Query     string
	DueBefore *int64
	DueAfter  *int64
	Sort      string
	Desc      bool
	Limit     int
	Offset    int
}

// ---------- storage ----------

type taskStore struct{ db *sql.DB }

func newTaskStore(db *sql.DB) *taskStore { return &taskStore{db: db} }

// Ordered, append-only migrations. PRAGMA user_version tracks how many have run,
// so existing databases created by older versions are upgraded in place.
var migrations = []string{
	`CREATE TABLE IF NOT EXISTS tasks (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		title      TEXT    NOT NULL,
		done       INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	)`,
	`ALTER TABLE tasks ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE tasks ADD COLUMN priority TEXT NOT NULL DEFAULT 'medium'`,
	`ALTER TABLE tasks ADD COLUMN due_at INTEGER`,
	`ALTER TABLE tasks ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE tasks ADD COLUMN completed_at INTEGER`,
	`UPDATE tasks SET updated_at = created_at WHERE updated_at = 0`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_done ON tasks(done)`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_due_at ON tasks(due_at)`,
}

func (s *taskStore) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		// PRAGMA does not accept bound parameters.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d version bump: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		log.Printf("applied migration %d", i+1)
	}
	return nil
}

func (s *taskStore) ping(ctx context.Context) error { return s.db.PingContext(ctx) }

const taskColumns = `id, title, description, done, priority, due_at, created_at, updated_at, completed_at`

type scanner interface{ Scan(dest ...any) error }

func scanTask(sc scanner) (Task, error) {
	var (
		t         Task
		done      int
		due, comp sql.NullInt64
	)
	if err := sc.Scan(&t.ID, &t.Title, &t.Description, &done, &t.Priority,
		&due, &t.CreatedAt, &t.UpdatedAt, &comp); err != nil {
		return Task{}, err
	}
	t.Done = done != 0
	if due.Valid {
		v := due.Int64
		t.DueAt = &v
	}
	if comp.Valid {
		v := comp.Int64
		t.CompletedAt = &v
	}
	return t, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullableInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (f listFilter) where() (string, []any) {
	var (
		clauses []string
		args    []any
	)
	if f.Done != nil {
		clauses = append(clauses, "done = ?")
		args = append(args, boolToInt(*f.Done))
	}
	if f.Priority != "" {
		clauses = append(clauses, "priority = ?")
		args = append(args, f.Priority)
	}
	if f.Query != "" {
		like := "%" + escapeLike(f.Query) + "%"
		clauses = append(clauses, `(title LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\')`)
		args = append(args, like, like)
	}
	if f.DueBefore != nil {
		clauses = append(clauses, "due_at IS NOT NULL AND due_at < ?")
		args = append(args, *f.DueBefore)
	}
	if f.DueAfter != nil {
		clauses = append(clauses, "due_at IS NOT NULL AND due_at > ?")
		args = append(args, *f.DueAfter)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *taskStore) list(ctx context.Context, f listFilter) ([]Task, int, error) {
	where, args := f.where()

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderExpr := sortColumns[f.Sort]
	if orderExpr == "" {
		orderExpr = "id"
	}
	dir := "ASC"
	if f.Desc {
		dir = "DESC"
	}
	// id as tiebreaker keeps pagination stable.
	query := `SELECT ` + taskColumns + ` FROM tasks` + where +
		` ORDER BY ` + orderExpr + ` ` + dir + `, id ASC LIMIT ? OFFSET ?`
	args = append(args, f.Limit, f.Offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	tasks := []Task{} // non-nil so JSON encodes as [] rather than null
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, 0, err
		}
		tasks = append(tasks, t)
	}
	return tasks, total, rows.Err()
}

func (s *taskStore) get(ctx context.Context, id int64) (Task, error) {
	t, err := scanTask(s.db.QueryRowContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, errNotFound
	}
	return t, err
}

func (s *taskStore) create(ctx context.Context, t Task) (Task, error) {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO tasks (title, description, done, priority, due_at, created_at, updated_at)
		 VALUES (?, ?, 0, ?, ?, ?, ?)`,
		t.Title, t.Description, t.Priority, nullableInt(t.DueAt), now, now)
	if err != nil {
		return Task{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Task{}, err
	}
	t.ID, t.CreatedAt, t.UpdatedAt = id, now, now
	t.Done, t.CompletedAt = false, nil
	return t, nil
}

// update persists every mutable field of t. It maintains completed_at
// automatically based on the done flag.
func (s *taskStore) update(ctx context.Context, t Task) (Task, error) {
	now := time.Now().Unix()

	var completed any
	if t.Done {
		if t.CompletedAt != nil {
			completed = *t.CompletedAt
		} else {
			completed = now
		}
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks
		    SET title = ?, description = ?, done = ?, priority = ?,
		        due_at = ?, updated_at = ?, completed_at = ?
		  WHERE id = ?`,
		t.Title, t.Description, boolToInt(t.Done), t.Priority,
		nullableInt(t.DueAt), now, completed, t.ID)
	if err != nil {
		return Task{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Task{}, err
	}
	if n == 0 {
		return Task{}, errNotFound
	}
	return s.get(ctx, t.ID)
}

func (s *taskStore) delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errNotFound
	}
	return nil
}

// deleteCompleted removes all finished tasks and returns how many were removed.
func (s *taskStore) deleteCompleted(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE done = 1`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *taskStore) stats(ctx context.Context) (Stats, error) {
	st := Stats{ByPriority: map[string]int{"low": 0, "medium": 0, "high": 0}}
	now := time.Now().Unix()

	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(done), 0),
		        COALESCE(SUM(CASE WHEN done = 0 AND due_at IS NOT NULL AND due_at < ? THEN 1 ELSE 0 END), 0)
		   FROM tasks`, now,
	).Scan(&st.Total, &st.Done, &st.Overdue)
	if err != nil {
		return Stats{}, err
	}
	st.Pending = st.Total - st.Done

	rows, err := s.db.QueryContext(ctx, `SELECT priority, COUNT(*) FROM tasks GROUP BY priority`)
	if err != nil {
		return Stats{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return Stats{}, err
		}
		st.ByPriority[p] = n
	}
	return st, rows.Err()
}

// ---------- http helpers ----------

type api struct{ store *taskStore }

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func parseID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid task id")
	}
	return id, nil
}

// decodeBody reads a size-limited JSON body, rejects unknown fields and
// rejects trailing data after the first JSON value.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("body must contain a single JSON object")
	}
	return nil
}

// ---------- validation ----------

func validateTitle(raw string) (string, string) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", "title is required"
	}
	if utf8.RuneCountInString(title) > maxTitleLen {
		return "", fmt.Sprintf("title must be at most %d characters", maxTitleLen)
	}
	return title, ""
}

func validateDescription(raw string) (string, string) {
	desc := strings.TrimSpace(raw)
	if utf8.RuneCountInString(desc) > maxDescLen {
		return "", fmt.Sprintf("description must be at most %d characters", maxDescLen)
	}
	return desc, ""
}

func validatePriority(raw string) (string, string) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if !validPriorities[p] {
		return "", "priority must be one of: low, medium, high"
	}
	return p, ""
}

func validateDue(p *int64) string {
	if p != nil && *p <= 0 {
		return "due_at must be a positive unix timestamp"
	}
	return ""
}

// parseListFilter turns query-string params into a validated filter.
func parseListFilter(r *http.Request) (listFilter, string) {
	q := r.URL.Query()
	f := listFilter{Limit: defaultLimit, Sort: "id"}

	if v := q.Get("done"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return f, "done must be true or false"
		}
		f.Done = &b
	}
	if v := q.Get("priority"); v != "" {
		p, msg := validatePriority(v)
		if msg != "" {
			return f, msg
		}
		f.Priority = p
	}
	f.Query = strings.TrimSpace(q.Get("q"))

	if v := q.Get("due_before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return f, "due_before must be a unix timestamp"
		}
		f.DueBefore = &n
	}
	if v := q.Get("due_after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return f, "due_after must be a unix timestamp"
		}
		f.DueAfter = &n
	}
	if v := q.Get("sort"); v != "" {
		if _, ok := sortColumns[v]; !ok {
			return f, "sort must be one of: id, title, created_at, updated_at, due_at, priority"
		}
		f.Sort = v
	}
	switch strings.ToLower(q.Get("order")) {
	case "", "asc":
	case "desc":
		f.Desc = true
	default:
		return f, "order must be asc or desc"
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLimit {
			return f, fmt.Sprintf("limit must be between 1 and %d", maxLimit)
		}
		f.Limit = n
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return f, "offset must be zero or greater"
		}
		f.Offset = n
	}
	return f, ""
}

// ---------- handlers ----------

// GET /healthz
func (a *api) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.store.ping(ctx); err != nil {
		log.Printf("health: %v", err)
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GET /tasks?done=&priority=&q=&due_before=&due_after=&sort=&order=&limit=&offset=
func (a *api) listTasks(w http.ResponseWriter, r *http.Request) {
	filter, msg := parseListFilter(r)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	tasks, total, err := a.store.list(r.Context(), filter)
	if err != nil {
		log.Printf("listTasks: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to list tasks")
		return
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	writeJSON(w, http.StatusOK, tasks)
}

// GET /tasks/stats
func (a *api) taskStats(w http.ResponseWriter, r *http.Request) {
	st, err := a.store.stats(r.Context())
	if err != nil {
		log.Printf("taskStats: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to compute stats")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// POST /tasks
func (a *api) createTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title       string  `json:"title"`
		Description string  `json:"description"`
		Priority    *string `json:"priority"`
		DueAt       *int64  `json:"due_at"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	title, msg := validateTitle(body.Title)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	desc, msg := validateDescription(body.Description)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	priority := defaultPrio
	if body.Priority != nil {
		p, msg := validatePriority(*body.Priority)
		if msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		priority = p
	}
	if msg := validateDue(body.DueAt); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	task, err := a.store.create(r.Context(), Task{
		Title: title, Description: desc, Priority: priority, DueAt: body.DueAt,
	})
	if err != nil {
		log.Printf("createTask: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to create task")
		return
	}
	w.Header().Set("Location", "/tasks/"+strconv.FormatInt(task.ID, 10))
	writeJSON(w, http.StatusCreated, task)
}

// GET /tasks/{id}
func (a *api) getTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	task, err := a.store.get(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		log.Printf("getTask: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to get task")
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// PATCH /tasks/{id} — send any subset of the fields below.
// Use "clear_due": true to remove an existing due date.
func (a *api) updateTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var body struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
		Done        *bool   `json:"done"`
		Priority    *string `json:"priority"`
		DueAt       *int64  `json:"due_at"`
		ClearDue    bool    `json:"clear_due"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.Title == nil && body.Description == nil && body.Done == nil &&
		body.Priority == nil && body.DueAt == nil && !body.ClearDue {
		writeError(w, http.StatusBadRequest, "nothing to update")
		return
	}
	if body.ClearDue && body.DueAt != nil {
		writeError(w, http.StatusBadRequest, "due_at and clear_due cannot be combined")
		return
	}

	current, err := a.store.get(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		log.Printf("updateTask get: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to update task")
		return
	}

	if body.Title != nil {
		t, msg := validateTitle(*body.Title)
		if msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		current.Title = t
	}
	if body.Description != nil {
		d, msg := validateDescription(*body.Description)
		if msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		current.Description = d
	}
	if body.Priority != nil {
		p, msg := validatePriority(*body.Priority)
		if msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		current.Priority = p
	}
	if body.DueAt != nil {
		if msg := validateDue(body.DueAt); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		current.DueAt = body.DueAt
	}
	if body.ClearDue {
		current.DueAt = nil
	}
	if body.Done != nil {
		if *body.Done != current.Done {
			current.CompletedAt = nil // recomputed by store.update
		}
		current.Done = *body.Done
	}

	task, err := a.store.update(r.Context(), current)
	if errors.Is(err, errNotFound) { // deleted between get and update
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		log.Printf("updateTask: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to update task")
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// setDone is shared by the /complete and /reopen shortcuts.
func (a *api) setDone(done bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseID(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		current, err := a.store.get(r.Context(), id)
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "task not found")
			return
		}
		if err != nil {
			log.Printf("setDone get: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to update task")
			return
		}
		if current.Done == done { // already in the requested state
			writeJSON(w, http.StatusOK, current)
			return
		}
		current.Done = done
		current.CompletedAt = nil

		task, err := a.store.update(r.Context(), current)
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "task not found")
			return
		}
		if err != nil {
			log.Printf("setDone: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to update task")
			return
		}
		writeJSON(w, http.StatusOK, task)
	}
}

// DELETE /tasks/{id}
func (a *api) deleteTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	err = a.store.delete(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		log.Printf("deleteTask: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /tasks/completed
func (a *api) clearCompleted(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.deleteCompleted(r.Context())
	if err != nil {
		log.Printf("clearCompleted: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to clear completed tasks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": n})
}

// ---------- middleware ----------

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func newRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b)
}

// requestID tags every request/response with an X-Request-ID.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if id == "" || len(id) > 64 {
			id = newRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		r.Header.Set("X-Request-ID", id)
		next.ServeHTTP(w, r)
	})
}

// recoverer turns panics into a 500 instead of dropping the connection.
func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic [%s] %s %s: %v",
					r.Header.Get("X-Request-ID"), r.Method, r.URL.Path, rec)
				writeError(w, http.StatusInternalServerError, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// cors is only enabled when CORS_ORIGIN is set.
func cors(origin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if origin == "" {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Request-ID")
			w.Header().Set("Access-Control-Expose-Headers", "X-Total-Count, X-Request-ID, Location")
			w.Header().Add("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("[%s] %s %s -> %d (%s)",
			r.Header.Get("X-Request-ID"), r.Method, r.URL.Path, rec.status, time.Since(start))
	})
}

// chain applies middleware so the first argument is the outermost layer.
func chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// ---------- wiring ----------

func (a *api) routes(cfg config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.health)

	mux.HandleFunc("GET /tasks", a.listTasks)
	mux.HandleFunc("POST /tasks", a.createTask)
	mux.HandleFunc("GET /tasks/stats", a.taskStats)
	mux.HandleFunc("DELETE /tasks/completed", a.clearCompleted)

	mux.HandleFunc("GET /tasks/{id}", a.getTask)
	mux.HandleFunc("PATCH /tasks/{id}", a.updateTask)
	mux.HandleFunc("DELETE /tasks/{id}", a.deleteTask)
	mux.HandleFunc("POST /tasks/{id}/complete", a.setDone(true))
	mux.HandleFunc("POST /tasks/{id}/reopen", a.setDone(false))

	return chain(mux,
		requestID,
		logRequests,
		recoverer,
		securityHeaders,
		cors(cfg.CORSOrigin),
	)
}

func main() {
	cfg := loadConfig()

	db, err := sql.Open("sqlite", cfg.DBPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // SQLite: one writer at a time

	store := newTaskStore(db)
	if err := store.migrate(context.Background()); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           (&api{store: store}).routes(cfg),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Graceful shutdown on Ctrl+C / SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("listening on %s (db: %s)", cfg.Addr, cfg.DBPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}
