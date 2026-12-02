package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- helpers ----------

func i64(v int64) *int64 { return &v }

// newTestDB opens a fresh in-memory database pinned to one connection.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	// Each new connection to :memory: gets its own empty database,
	// so pin the pool to a single connection.
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// newTestStore builds a migrated store on a fresh in-memory DB.
func newTestStore(t *testing.T) *taskStore {
	t.Helper()

	store := newTaskStore(newTestDB(t))
	if err := store.migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return store
}

// newTestHandlerCfg builds the full router with the given config.
func newTestHandlerCfg(t *testing.T, cfg config) http.Handler {
	t.Helper()
	return (&api{store: newTestStore(t)}).routes(cfg)
}

// newTestHandler builds the full router with default config.
func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	return newTestHandlerCfg(t, config{})
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func doWithHeaders(t *testing.T, h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeTask(t *testing.T, rec *httptest.ResponseRecorder) Task {
	t.Helper()
	var task Task
	if err := json.NewDecoder(rec.Body).Decode(&task); err != nil {
		t.Fatalf("decode task: %v (body=%q)", err, rec.Body.String())
	}
	return task
}

func decodeTasks(t *testing.T, rec *httptest.ResponseRecorder) []Task {
	t.Helper()
	var tasks []Task
	if err := json.NewDecoder(rec.Body).Decode(&tasks); err != nil {
		t.Fatalf("decode tasks: %v (body=%q)", err, rec.Body.String())
	}
	return tasks
}

// mustCreate POSTs a task and fails the test unless it returns 201.
func mustCreate(t *testing.T, h http.Handler, body string) Task {
	t.Helper()
	rec := do(t, h, "POST", "/tasks", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s: status = %d, want 201 (body=%s)", body, rec.Code, rec.Body.String())
	}
	return decodeTask(t, rec)
}

// listTitles returns the titles of the tasks returned by GET path.
func listTitles(t *testing.T, h http.Handler, path string) []string {
	t.Helper()
	rec := do(t, h, "GET", path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want 200 (body=%s)", path, rec.Code, rec.Body.String())
	}
	var titles []string
	for _, task := range decodeTasks(t, rec) {
		titles = append(titles, task.Title)
	}
	return titles
}

func assertTitles(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("titles = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("titles = %v, want %v", got, want)
		}
	}
}

// ---------- list ----------

func TestListEmptyReturnsArray(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "GET", "/tasks", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Fatalf("body = %q, want []", got)
	}
	if got := rec.Header().Get("X-Total-Count"); got != "0" {
		t.Errorf("X-Total-Count = %q, want 0", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

func TestListOrdering(t *testing.T) {
	h := newTestHandler(t)
	for _, title := range []string{"a", "b", "c"} {
		mustCreate(t, h, `{"title":"`+title+`"}`)
	}

	assertTitles(t, listTitles(t, h, "/tasks"), "a", "b", "c")
}

func TestListFilterDone(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"open-1"}`)
	mustCreate(t, h, `{"title":"closed-1"}`)
	mustCreate(t, h, `{"title":"open-2"}`)
	do(t, h, "POST", "/tasks/2/complete", "")

	assertTitles(t, listTitles(t, h, "/tasks?done=true"), "closed-1")
	assertTitles(t, listTitles(t, h, "/tasks?done=false"), "open-1", "open-2")
	assertTitles(t, listTitles(t, h, "/tasks"), "open-1", "closed-1", "open-2")
}

func TestListFilterPriority(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"l","priority":"low"}`)
	mustCreate(t, h, `{"title":"m"}`)
	mustCreate(t, h, `{"title":"h1","priority":"high"}`)
	mustCreate(t, h, `{"title":"h2","priority":"HIGH"}`)

	assertTitles(t, listTitles(t, h, "/tasks?priority=high"), "h1", "h2")
	assertTitles(t, listTitles(t, h, "/tasks?priority=low"), "l")
	assertTitles(t, listTitles(t, h, "/tasks?priority=MEDIUM"), "m")
}

func TestListSearch(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"Buy milk"}`)
	mustCreate(t, h, `{"title":"Write report","description":"remember the receipts"}`)
	mustCreate(t, h, `{"title":"100% done"}`)
	mustCreate(t, h, `{"title":"snake_case"}`)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"title substring", "milk", []string{"Buy milk"}},
		{"case insensitive", "MILK", []string{"Buy milk"}},
		{"description match", "receipts", []string{"Write report"}},
		{"percent is literal", "%25", []string{"100% done"}},
		{"underscore is literal", "_", []string{"snake_case"}},
		{"no match", "zzz", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertTitles(t, listTitles(t, h, "/tasks?q="+tc.query), tc.want...)
		})
	}
}

func TestListFilterDueDates(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"d100","due_at":100}`)
	mustCreate(t, h, `{"title":"d200","due_at":200}`)
	mustCreate(t, h, `{"title":"d300","due_at":300}`)
	mustCreate(t, h, `{"title":"no-due"}`)

	assertTitles(t, listTitles(t, h, "/tasks?due_before=250"), "d100", "d200")
	assertTitles(t, listTitles(t, h, "/tasks?due_after=150"), "d200", "d300")
	assertTitles(t, listTitles(t, h, "/tasks?due_after=150&due_before=250"), "d200")
	// Boundaries are exclusive.
	assertTitles(t, listTitles(t, h, "/tasks?due_before=200"), "d100")
	assertTitles(t, listTitles(t, h, "/tasks?due_after=200"), "d300")
}

func TestListSorting(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"banana","priority":"low","due_at":300}`)
	mustCreate(t, h, `{"title":"Apple","priority":"high","due_at":100}`)
	mustCreate(t, h, `{"title":"cherry","priority":"medium","due_at":200}`)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"title asc (case-insensitive)", "sort=title", []string{"Apple", "banana", "cherry"}},
		{"title desc", "sort=title&order=desc", []string{"cherry", "banana", "Apple"}},
		{"priority asc", "sort=priority", []string{"banana", "cherry", "Apple"}},
		{"priority desc", "sort=priority&order=desc", []string{"Apple", "cherry", "banana"}},
		{"due_at asc", "sort=due_at", []string{"Apple", "cherry", "banana"}},
		{"due_at desc", "sort=due_at&order=desc", []string{"banana", "cherry", "Apple"}},
		{"id desc", "sort=id&order=desc", []string{"cherry", "Apple", "banana"}},
		{"created_at ties fall back to id", "sort=created_at", []string{"banana", "Apple", "cherry"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertTitles(t, listTitles(t, h, "/tasks?"+tc.query), tc.want...)
		})
	}
}

func TestListPagination(t *testing.T) {
	h := newTestHandler(t)
	for i := 1; i <= 5; i++ {
		mustCreate(t, h, fmt.Sprintf(`{"title":"t%d"}`, i))
	}

	rec := do(t, h, "GET", "/tasks?limit=2&offset=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Total-Count"); got != "5" {
		t.Errorf("X-Total-Count = %q, want 5 (total ignores limit/offset)", got)
	}
	tasks := decodeTasks(t, rec)
	if len(tasks) != 2 || tasks[0].Title != "t2" || tasks[1].Title != "t3" {
		t.Errorf("page = %+v, want [t2 t3]", tasks)
	}

	// Last partial page.
	assertTitles(t, listTitles(t, h, "/tasks?limit=2&offset=4"), "t5")

	// Offset past the end yields an empty array, not null.
	rec = do(t, h, "GET", "/tasks?offset=100", "")
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Errorf("body = %q, want []", got)
	}
	if got := rec.Header().Get("X-Total-Count"); got != "5" {
		t.Errorf("X-Total-Count = %q, want 5", got)
	}
}

func TestListTotalCountRespectsFilters(t *testing.T) {
	h := newTestHandler(t)
	for i := 0; i < 4; i++ {
		mustCreate(t, h, `{"title":"x","priority":"high"}`)
	}
	mustCreate(t, h, `{"title":"y","priority":"low"}`)

	rec := do(t, h, "GET", "/tasks?priority=high&limit=1", "")
	if got := rec.Header().Get("X-Total-Count"); got != "4" {
		t.Errorf("X-Total-Count = %q, want 4", got)
	}
	if n := len(decodeTasks(t, rec)); n != 1 {
		t.Errorf("len = %d, want 1", n)
	}
}

func TestListInvalidParams(t *testing.T) {
	h := newTestHandler(t)

	tests := []struct {
		name  string
		query string
	}{
		{"bad done", "done=maybe"},
		{"bad priority", "priority=urgent"},
		{"bad due_before", "due_before=tomorrow"},
		{"bad due_after", "due_after=1.5"},
		{"unknown sort", "sort=bogus"},
		{"sql injection in sort", "sort=id;DROP%20TABLE%20tasks"},
		{"bad order", "order=sideways"},
		{"limit zero", "limit=0"},
		{"limit too big", "limit=" + strconv.Itoa(maxLimit+1)},
		{"limit not a number", "limit=abc"},
		{"negative offset", "offset=-1"},
		{"offset not a number", "offset=x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, "GET", "/tasks?"+tc.query, "")
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}

	// The table must still exist after the injection attempt.
	if rec := do(t, h, "GET", "/tasks", ""); rec.Code != http.StatusOK {
		t.Errorf("list after injection attempt = %d, want 200", rec.Code)
	}
}

func TestParseListFilterDefaults(t *testing.T) {
	req := httptest.NewRequest("GET", "/tasks", nil)
	f, msg := parseListFilter(req)
	if msg != "" {
		t.Fatalf("unexpected error: %s", msg)
	}
	if f.Limit != defaultLimit || f.Sort != "id" || f.Desc || f.Offset != 0 {
		t.Errorf("defaults = %+v", f)
	}
	if f.Done != nil || f.Priority != "" || f.Query != "" || f.DueBefore != nil || f.DueAfter != nil {
		t.Errorf("filters should be unset by default: %+v", f)
	}
}

// ---------- create / get ----------

func TestCreateAndGet(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "POST", "/tasks", `{"title":"  write tests  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", rec.Code)
	}
	created := decodeTask(t, rec)
	if created.Title != "write tests" {
		t.Errorf("title = %q, want trimmed %q", created.Title, "write tests")
	}
	if created.Done {
		t.Error("new task should not be done")
	}
	if loc := rec.Header().Get("Location"); loc != "/tasks/1" {
		t.Errorf("Location = %q, want /tasks/1", loc)
	}

	rec = do(t, h, "GET", "/tasks/1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200", rec.Code)
	}
	got := decodeTask(t, rec)
	if got != created {
		t.Errorf("got %+v, want %+v", got, created)
	}
}

func TestCreateDefaults(t *testing.T) {
	h := newTestHandler(t)
	before := time.Now().Unix()
	task := mustCreate(t, h, `{"title":"defaults"}`)
	after := time.Now().Unix()

	if task.Priority != "medium" {
		t.Errorf("priority = %q, want medium", task.Priority)
	}
	if task.Description != "" {
		t.Errorf("description = %q, want empty", task.Description)
	}
	if task.DueAt != nil || task.CompletedAt != nil {
		t.Errorf("due/completed should be nil: %+v", task)
	}
	if task.CreatedAt < before || task.CreatedAt > after {
		t.Errorf("created_at = %d, want within [%d, %d]", task.CreatedAt, before, after)
	}
	if task.UpdatedAt != task.CreatedAt {
		t.Errorf("updated_at = %d, want == created_at %d", task.UpdatedAt, task.CreatedAt)
	}
}

func TestCreateWithAllFields(t *testing.T) {
	h := newTestHandler(t)
	task := mustCreate(t, h,
		`{"title":"ship it","description":"  before friday  ","priority":"High","due_at":1900000000}`)

	if task.Title != "ship it" || task.Description != "before friday" || task.Priority != "high" {
		t.Errorf("got %+v", task)
	}
	if task.DueAt == nil || *task.DueAt != 1900000000 {
		t.Errorf("due_at = %v, want 1900000000", task.DueAt)
	}

	// Round-trips through storage.
	got := decodeTask(t, do(t, h, "GET", "/tasks/1", ""))
	if got.DueAt == nil || *got.DueAt != 1900000000 || got.Priority != "high" || got.Description != "before friday" {
		t.Errorf("stored task = %+v", got)
	}
}

func TestCreateUnicodeTitle(t *testing.T) {
	h := newTestHandler(t)

	// maxTitleLen is measured in runes, not bytes.
	ok := strings.Repeat("é", maxTitleLen)
	if rec := do(t, h, "POST", "/tasks", `{"title":"`+ok+`"}`); rec.Code != http.StatusCreated {
		t.Errorf("exactly %d runes: status = %d, want 201", maxTitleLen, rec.Code)
	}
	tooLong := strings.Repeat("é", maxTitleLen+1)
	if rec := do(t, h, "POST", "/tasks", `{"title":"`+tooLong+`"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("%d runes: status = %d, want 400", maxTitleLen+1, rec.Code)
	}
}

func TestCreateValidation(t *testing.T) {
	h := newTestHandler(t)

	tests := []struct {
		name string
		body string
	}{
		{"malformed json", `{"title":`},
		{"empty title", `{"title":""}`},
		{"whitespace title", `{"title":"   "}`},
		{"missing title", `{}`},
		{"unknown field", `{"title":"x","bogus":1}`},
		{"title too long", `{"title":"` + strings.Repeat("a", maxTitleLen+1) + `"}`},
		{"description too long", `{"title":"x","description":"` + strings.Repeat("a", maxDescLen+1) + `"}`},
		{"invalid priority", `{"title":"x","priority":"urgent"}`},
		{"empty priority", `{"title":"x","priority":""}`},
		{"zero due_at", `{"title":"x","due_at":0}`},
		{"negative due_at", `{"title":"x","due_at":-5}`},
		{"string due_at", `{"title":"x","due_at":"soon"}`},
		{"wrong title type", `{"title":123}`},
		{"trailing second object", `{"title":"a"}{"title":"b"}`},
		{"trailing garbage", `{"title":"a"} nope`},
		{"json array", `[{"title":"a"}]`},
		{"client cannot set id", `{"title":"x","id":99}`},
		{"client cannot set done", `{"title":"x","done":true}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, "POST", "/tasks", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}

	// Nothing should have been stored by any of the rejected requests.
	if got := strings.TrimSpace(do(t, h, "GET", "/tasks", "").Body.String()); got != "[]" {
		t.Errorf("tasks after rejected creates = %s, want []", got)
	}
}

func TestCreateBodyTooLarge(t *testing.T) {
	h := newTestHandler(t)

	body := `{"title":"` + strings.Repeat("a", maxBodyBytes) + `"}`
	rec := do(t, h, "POST", "/tasks", body)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestErrorResponsesAreJSON(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "POST", "/tasks", `{}`)
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body["error"] != "title is required" {
		t.Errorf("error = %q, want %q", body["error"], "title is required")
	}
}

func TestGetErrors(t *testing.T) {
	h := newTestHandler(t)

	tests := []struct {
		name   string
		path   string
		status int
	}{
		{"not found", "/tasks/999", http.StatusNotFound},
		{"non-numeric id", "/tasks/abc", http.StatusBadRequest},
		{"zero id", "/tasks/0", http.StatusBadRequest},
		{"negative id", "/tasks/-5", http.StatusBadRequest},
		{"id overflows int64", "/tasks/99999999999999999999", http.StatusBadRequest},
		{"unknown route", "/nope", http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, "GET", tc.path, "")
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
		})
	}
}

// ---------- patch ----------

func TestPatch(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"original"}`)

	// Mark done only; title must be preserved.
	rec := do(t, h, "PATCH", "/tasks/1", `{"done":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	task := decodeTask(t, rec)
	if !task.Done || task.Title != "original" {
		t.Errorf("got %+v, want done=true title=original", task)
	}

	// Change title only; done must be preserved.
	rec = do(t, h, "PATCH", "/tasks/1", `{"title":"renamed"}`)
	task = decodeTask(t, rec)
	if !task.Done || task.Title != "renamed" {
		t.Errorf("got %+v, want done=true title=renamed", task)
	}

	// Un-done explicitly with false (pointer field distinguishes from absent).
	rec = do(t, h, "PATCH", "/tasks/1", `{"done":false}`)
	task = decodeTask(t, rec)
	if task.Done {
		t.Errorf("done = true, want false")
	}
}

func TestPatchMultipleFieldsAtOnce(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"old"}`)

	rec := do(t, h, "PATCH", "/tasks/1",
		`{"title":"new","description":"details","priority":"low","due_at":500,"done":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	task := decodeTask(t, rec)
	if task.Title != "new" || task.Description != "details" || task.Priority != "low" || !task.Done {
		t.Errorf("got %+v", task)
	}
	if task.DueAt == nil || *task.DueAt != 500 {
		t.Errorf("due_at = %v, want 500", task.DueAt)
	}
}

func TestPatchPreservesUntouchedFields(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"keep","description":"desc","priority":"high","due_at":777}`)

	task := decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"title":"changed"}`))
	if task.Description != "desc" || task.Priority != "high" {
		t.Errorf("untouched fields changed: %+v", task)
	}
	if task.DueAt == nil || *task.DueAt != 777 {
		t.Errorf("due_at = %v, want 777", task.DueAt)
	}
}

func TestPatchDescriptionAndPriority(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x","description":"first"}`)

	task := decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"description":"  second  ","priority":"HIGH"}`))
	if task.Description != "second" || task.Priority != "high" {
		t.Errorf("got %+v", task)
	}

	// Empty string is a valid way to clear the description.
	task = decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"description":""}`))
	if task.Description != "" {
		t.Errorf("description = %q, want empty", task.Description)
	}
}

func TestPatchDueDate(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x"}`)

	task := decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"due_at":1234}`))
	if task.DueAt == nil || *task.DueAt != 1234 {
		t.Fatalf("due_at = %v, want 1234", task.DueAt)
	}

	task = decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"clear_due":true}`))
	if task.DueAt != nil {
		t.Errorf("due_at = %v, want nil after clear_due", *task.DueAt)
	}

	// clear_due:false is a no-op on its own, so the patch has nothing to do.
	rec := do(t, h, "PATCH", "/tasks/1", `{"clear_due":false}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("clear_due:false alone: status = %d, want 400", rec.Code)
	}

	// due_at and clear_due contradict each other.
	rec = do(t, h, "PATCH", "/tasks/1", `{"due_at":10,"clear_due":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("conflicting due fields: status = %d, want 400", rec.Code)
	}
}

func TestPatchCompletedAtLifecycle(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x"}`)

	task := decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"done":true}`))
	if task.CompletedAt == nil {
		t.Fatal("completed_at should be set when marked done")
	}
	first := *task.CompletedAt

	// Marking done again must not move the completion time.
	task = decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"done":true}`))
	if task.CompletedAt == nil || *task.CompletedAt != first {
		t.Errorf("completed_at = %v, want unchanged %d", task.CompletedAt, first)
	}

	// Editing another field while done keeps it as well.
	task = decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"title":"y"}`))
	if task.CompletedAt == nil || *task.CompletedAt != first {
		t.Errorf("completed_at = %v after title edit, want %d", task.CompletedAt, first)
	}

	task = decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"done":false}`))
	if task.CompletedAt != nil {
		t.Errorf("completed_at = %d, want nil after reopening", *task.CompletedAt)
	}
}

func TestPatchUpdatesTimestamp(t *testing.T) {
	h := newTestHandler(t)
	created := mustCreate(t, h, `{"title":"x"}`)

	updated := decodeTask(t, do(t, h, "PATCH", "/tasks/1", `{"title":"y"}`))
	if updated.UpdatedAt < created.UpdatedAt {
		t.Errorf("updated_at went backwards: %d -> %d", created.UpdatedAt, updated.UpdatedAt)
	}
	if updated.CreatedAt != created.CreatedAt {
		t.Errorf("created_at changed: %d -> %d", created.CreatedAt, updated.CreatedAt)
	}
}

func TestPatchErrors(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x"}`)

	tests := []struct {
		name   string
		path   string
		body   string
		status int
	}{
		{"empty patch", "/tasks/1", `{}`, http.StatusBadRequest},
		{"blank title", "/tasks/1", `{"title":"  "}`, http.StatusBadRequest},
		{"bad json", "/tasks/1", `nope`, http.StatusBadRequest},
		{"bad id", "/tasks/x", `{"done":true}`, http.StatusBadRequest},
		{"missing task", "/tasks/42", `{"done":true}`, http.StatusNotFound},
		{"unknown field", "/tasks/1", `{"bogus":true}`, http.StatusBadRequest},
		{"invalid priority", "/tasks/1", `{"priority":"urgent"}`, http.StatusBadRequest},
		{"description too long", "/tasks/1", `{"description":"` + strings.Repeat("a", maxDescLen+1) + `"}`, http.StatusBadRequest},
		{"title too long", "/tasks/1", `{"title":"` + strings.Repeat("a", maxTitleLen+1) + `"}`, http.StatusBadRequest},
		{"zero due_at", "/tasks/1", `{"due_at":0}`, http.StatusBadRequest},
		{"negative due_at", "/tasks/1", `{"due_at":-1}`, http.StatusBadRequest},
		{"done wrong type", "/tasks/1", `{"done":"yes"}`, http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, "PATCH", tc.path, tc.body)
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d (body=%s)", rec.Code, tc.status, rec.Body.String())
			}
		})
	}

	// A rejected patch must leave the task untouched.
	got := decodeTask(t, do(t, h, "GET", "/tasks/1", ""))
	if got.Title != "x" || got.Priority != "medium" || got.Done {
		t.Errorf("task mutated by rejected patches: %+v", got)
	}
}

// ---------- complete / reopen ----------

func TestCompleteAndReopen(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x"}`)

	rec := do(t, h, "POST", "/tasks/1/complete", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("complete status = %d, want 200", rec.Code)
	}
	task := decodeTask(t, rec)
	if !task.Done || task.CompletedAt == nil {
		t.Fatalf("after complete: %+v", task)
	}
	completedAt := *task.CompletedAt

	// Idempotent: completing again returns the same task unchanged.
	task = decodeTask(t, do(t, h, "POST", "/tasks/1/complete", ""))
	if !task.Done || task.CompletedAt == nil || *task.CompletedAt != completedAt {
		t.Errorf("second complete changed task: %+v", task)
	}

	rec = do(t, h, "POST", "/tasks/1/reopen", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reopen status = %d, want 200", rec.Code)
	}
	task = decodeTask(t, rec)
	if task.Done || task.CompletedAt != nil {
		t.Errorf("after reopen: %+v", task)
	}

	// Idempotent as well.
	task = decodeTask(t, do(t, h, "POST", "/tasks/1/reopen", ""))
	if task.Done {
		t.Errorf("second reopen: %+v", task)
	}
}

func TestCompleteReopenErrors(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"x"}`)

	tests := []struct {
		name   string
		method string
		path   string
		status int
	}{
		{"complete missing", "POST", "/tasks/99/complete", http.StatusNotFound},
		{"reopen missing", "POST", "/tasks/99/reopen", http.StatusNotFound},
		{"complete bad id", "POST", "/tasks/abc/complete", http.StatusBadRequest},
		{"reopen bad id", "POST", "/tasks/0/reopen", http.StatusBadRequest},
		{"complete wrong method", "GET", "/tasks/1/complete", http.StatusMethodNotAllowed},
		{"reopen wrong method", "DELETE", "/tasks/1/reopen", http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, tc.method, tc.path, "")
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
		})
	}
}

// ---------- delete ----------

func TestDelete(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"bye"}`)

	rec := do(t, h, "DELETE", "/tasks/1", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 response should have empty body, got %q", rec.Body.String())
	}

	if rec = do(t, h, "GET", "/tasks/1", ""); rec.Code != http.StatusNotFound {
		t.Errorf("get after delete = %d, want 404", rec.Code)
	}
	if rec = do(t, h, "DELETE", "/tasks/1", ""); rec.Code != http.StatusNotFound {
		t.Errorf("second delete = %d, want 404", rec.Code)
	}
}

func TestDeleteBadID(t *testing.T) {
	h := newTestHandler(t)

	if rec := do(t, h, "DELETE", "/tasks/abc", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestDeleteDoesNotReuseIDs(t *testing.T) {
	h := newTestHandler(t)
	mustCreate(t, h, `{"title":"one"}`)
	do(t, h, "DELETE", "/tasks/1", "")

	// AUTOINCREMENT guarantees ids are never recycled.
	task := mustCreate(t, h, `{"title":"two"}`)
	if task.ID != 2 {
		t.Errorf("id = %d, want 2", task.ID)
	}
}

func TestClearCompleted(t *testing.T) {
	h := newTestHandler(t)
	for _, title := range []string{"a", "b", "c"} {
		mustCreate(t, h, `{"title":"`+title+`"}`)
	}
	do(t, h, "POST", "/tasks/1/complete", "")
	do(t, h, "POST", "/tasks/3/complete", "")

	// "completed" must route to the bulk handler, not be parsed as an {id}.
	rec := do(t, h, "DELETE", "/tasks/completed", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp map[string]int64
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["deleted"] != 2 {
		t.Errorf("deleted = %d, want 2", resp["deleted"])
	}
	assertTitles(t, listTitles(t, h, "/tasks"), "b")

	// Nothing left to clear.
	rec = do(t, h, "DELETE", "/tasks/completed", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second clear status = %d, want 200", rec.Code)
	}
	resp = nil
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp["deleted"] != 0 {
		t.Errorf("deleted = %d, want 0", resp["deleted"])
	}
}

// ---------- stats ----------

func TestStatsEmpty(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "GET", "/tasks/stats", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var st Stats
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.Total != 0 || st.Done != 0 || st.Pending != 0 || st.Overdue != 0 {
		t.Errorf("stats = %+v, want all zero", st)
	}
	for _, p := range []string{"low", "medium", "high"} {
		if n, ok := st.ByPriority[p]; !ok || n != 0 {
			t.Errorf("by_priority[%s] = %d (present=%v), want 0 and present", p, n, ok)
		}
	}
}

func TestStats(t *testing.T) {
	h := newTestHandler(t)
	future := time.Now().Add(48 * time.Hour).Unix()

	mustCreate(t, h, `{"title":"overdue","priority":"high","due_at":1}`)
	mustCreate(t, h, fmt.Sprintf(`{"title":"upcoming","priority":"low","due_at":%d}`, future))
	mustCreate(t, h, `{"title":"done but past due","due_at":1}`)
	mustCreate(t, h, `{"title":"no due","priority":"high"}`)
	do(t, h, "POST", "/tasks/3/complete", "")

	rec := do(t, h, "GET", "/tasks/stats", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var st Stats
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if st.Total != 4 || st.Done != 1 || st.Pending != 3 {
		t.Errorf("counts = %+v, want total=4 done=1 pending=3", st)
	}
	if st.Overdue != 1 {
		t.Errorf("overdue = %d, want 1 (completed tasks are never overdue)", st.Overdue)
	}
	want := map[string]int{"high": 2, "medium": 1, "low": 1}
	for p, n := range want {
		if st.ByPriority[p] != n {
			t.Errorf("by_priority[%s] = %d, want %d", p, st.ByPriority[p], n)
		}
	}
}

func TestStatsRouteNotCapturedByID(t *testing.T) {
	h := newTestHandler(t)

	// "stats" must hit the stats handler rather than failing id parsing.
	rec := do(t, h, "GET", "/tasks/stats", "")
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

// ---------- health & routing ----------

func TestHealth(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "GET", "/healthz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "ok" {
		t.Errorf("status field = %q, want ok", body["status"])
	}
}

func TestHealthReportsDatabaseFailure(t *testing.T) {
	db := newTestDB(t)
	store := newTaskStore(db)
	if err := store.migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	h := (&api{store: store}).routes(config{})

	db.Close() // simulate the database going away

	rec := do(t, h, "GET", "/healthz", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newTestHandler(t)

	// Go 1.22+ ServeMux returns 405 automatically for known paths
	// registered under other methods.
	tests := []struct {
		method string
		path   string
	}{
		{"PUT", "/tasks/1"},
		{"PATCH", "/tasks"},
		{"POST", "/healthz"},
		{"PUT", "/tasks/stats"},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := do(t, h, tc.method, tc.path, `{}`)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want 405", rec.Code)
			}
		})
	}
}

// ---------- middleware ----------

func TestRequestIDGenerated(t *testing.T) {
	h := newTestHandler(t)

	id := do(t, h, "GET", "/healthz", "").Header().Get("X-Request-ID")
	if len(id) != 16 {
		t.Errorf("generated id = %q, want 16 hex chars", id)
	}
	other := do(t, h, "GET", "/healthz", "").Header().Get("X-Request-ID")
	if id == other {
		t.Errorf("two requests got the same id %q", id)
	}
}

func TestRequestIDPropagated(t *testing.T) {
	h := newTestHandler(t)

	rec := doWithHeaders(t, h, "GET", "/healthz", map[string]string{"X-Request-ID": "trace-abc-123"})
	if got := rec.Header().Get("X-Request-ID"); got != "trace-abc-123" {
		t.Errorf("X-Request-ID = %q, want caller-supplied value", got)
	}

	// Absurdly long ids are replaced rather than echoed back.
	long := strings.Repeat("x", 65)
	rec = doWithHeaders(t, h, "GET", "/healthz", map[string]string{"X-Request-ID": long})
	if got := rec.Header().Get("X-Request-ID"); got == long || got == "" {
		t.Errorf("X-Request-ID = %q, want a freshly generated id", got)
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := newTestHandler(t)

	rec := do(t, h, "GET", "/tasks", "")
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestCORSDisabledByDefault(t *testing.T) {
	h := newTestHandler(t)

	rec := doWithHeaders(t, h, "GET", "/tasks", map[string]string{"Origin": "https://example.com"})
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want empty when CORS is off", got)
	}
}

func TestCORSEnabled(t *testing.T) {
	h := newTestHandlerCfg(t, config{CORSOrigin: "https://example.com"})

	rec := do(t, h, "GET", "/tasks", "")
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "X-Total-Count") {
		t.Errorf("Access-Control-Expose-Headers = %q, want to include X-Total-Count", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want to include Origin", got)
	}

	// Preflight is answered by the middleware without reaching the mux.
	rec = do(t, h, "OPTIONS", "/tasks", "")
	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "PATCH") {
		t.Errorf("Access-Control-Allow-Methods = %q, want to include PATCH", got)
	}
}

func TestRecovererTurnsPanicInto500(t *testing.T) {
	boom := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("kaboom")
	})
	h := chain(boom, requestID, recoverer)

	rec := do(t, h, "GET", "/anything", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["error"] != "internal server error" {
		t.Errorf("error = %q", body["error"])
	}
	if strings.Contains(rec.Body.String(), "kaboom") {
		t.Error("panic value must not leak to the client")
	}
}

func TestChainOrder(t *testing.T) {
	var calls []string
	mk := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, name+":in")
				next.ServeHTTP(w, r)
				calls = append(calls, name+":out")
			})
		}
	}
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "handler")
	})

	chain(final, mk("a"), mk("b"), mk("c")).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	want := []string{"a:in", "b:in", "c:in", "handler", "c:out", "b:out", "a:out"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", calls, want)
	}
}

func TestStatusRecorderCapturesStatus(t *testing.T) {
	inner := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: inner, status: http.StatusOK}

	rec.WriteHeader(http.StatusTeapot)
	if rec.status != http.StatusTeapot {
		t.Errorf("status = %d, want 418", rec.status)
	}
	if inner.Code != http.StatusTeapot {
		t.Errorf("underlying status = %d, want 418", inner.Code)
	}
}

// ---------- concurrency ----------

func TestConcurrentCreates(t *testing.T) {
	h := newTestHandler(t)

	const n = 20
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = make(map[int64]bool)
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := do(t, h, "POST", "/tasks", fmt.Sprintf(`{"title":"task %d"}`, i))
			if rec.Code != http.StatusCreated {
				t.Errorf("create %d: status = %d, want 201 (body=%s)", i, rec.Code, rec.Body.String())
				return
			}
			var task Task
			if err := json.NewDecoder(rec.Body).Decode(&task); err != nil {
				t.Errorf("create %d: decode: %v", i, err)
				return
			}
			mu.Lock()
			ids[task.ID] = true
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if len(ids) != n {
		t.Errorf("got %d unique ids, want %d", len(ids), n)
	}
	rec := do(t, h, "GET", "/tasks", "")
	if got := rec.Header().Get("X-Total-Count"); got != strconv.Itoa(n) {
		t.Errorf("X-Total-Count = %q, want %d", got, n)
	}
}

// ---------- store ----------

func TestStoreCRUD(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	created, err := s.create(ctx, Task{Title: "store task", Description: "d", Priority: "high", DueAt: i64(42)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.ID == 0 || created.Done || created.CompletedAt != nil {
		t.Errorf("created = %+v", created)
	}

	got, err := s.get(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Title != "store task" || got.Priority != "high" || got.DueAt == nil || *got.DueAt != 42 {
		t.Errorf("got = %+v", got)
	}

	got.Title = "renamed"
	got.Done = true
	updated, err := s.update(ctx, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Title != "renamed" || !updated.Done || updated.CompletedAt == nil {
		t.Errorf("updated = %+v", updated)
	}

	if err := s.delete(ctx, created.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.get(ctx, created.ID); !errors.Is(err, errNotFound) {
		t.Errorf("get after delete: err = %v, want errNotFound", err)
	}
}

func TestStoreNotFoundErrors(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	if _, err := s.get(ctx, 123); !errors.Is(err, errNotFound) {
		t.Errorf("get: err = %v, want errNotFound", err)
	}
	if _, err := s.update(ctx, Task{ID: 123, Title: "x", Priority: "low"}); !errors.Is(err, errNotFound) {
		t.Errorf("update: err = %v, want errNotFound", err)
	}
	if err := s.delete(ctx, 123); !errors.Is(err, errNotFound) {
		t.Errorf("delete: err = %v, want errNotFound", err)
	}
}

func TestStoreDeleteCompleted(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	for i := 0; i < 3; i++ {
		task, err := s.create(ctx, Task{Title: fmt.Sprintf("t%d", i), Priority: "medium"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if i != 1 {
			task.Done = true
			if _, err := s.update(ctx, task); err != nil {
				t.Fatalf("update: %v", err)
			}
		}
	}

	n, err := s.deleteCompleted(ctx)
	if err != nil {
		t.Fatalf("deleteCompleted: %v", err)
	}
	if n != 2 {
		t.Errorf("deleted = %d, want 2", n)
	}
	tasks, total, err := s.list(ctx, listFilter{Limit: 10, Sort: "id"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(tasks) != 1 || tasks[0].Title != "t1" {
		t.Errorf("remaining = %+v (total %d)", tasks, total)
	}
}

func TestStoreListFilterCombination(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	seed := []Task{
		{Title: "alpha", Priority: "high", DueAt: i64(100)},
		{Title: "beta", Priority: "high", DueAt: i64(200)},
		{Title: "gamma", Priority: "low", DueAt: i64(150)},
	}
	for _, task := range seed {
		if _, err := s.create(ctx, task); err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	f := listFilter{Priority: "high", DueBefore: i64(300), DueAfter: i64(150), Limit: 10, Sort: "id"}
	tasks, total, err := s.list(ctx, f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(tasks) != 1 || tasks[0].Title != "beta" {
		t.Errorf("filtered = %+v (total %d), want only beta", tasks, total)
	}
}

// ---------- migrations ----------

func schemaVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	return v
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := newTestDB(t)
	s := newTaskStore(db)

	for i := 0; i < 3; i++ {
		if err := s.migrate(context.Background()); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}
	if got := schemaVersion(t, db); got != len(migrations) {
		t.Errorf("user_version = %d, want %d", got, len(migrations))
	}
}

func TestMigrateUpgradesLegacySchema(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// The original, pre-extension schema with a row already in it.
	_, err := db.Exec(`CREATE TABLE tasks (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		title      TEXT    NOT NULL,
		done       INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	)`)
	if err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (title, done, created_at) VALUES ('legacy', 1, 1700000000)`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	s := newTaskStore(db)
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	got, err := s.get(ctx, 1)
	if err != nil {
		t.Fatalf("get legacy row: %v", err)
	}
	if got.Title != "legacy" || !got.Done || got.CreatedAt != 1700000000 {
		t.Errorf("legacy fields lost: %+v", got)
	}
	if got.Priority != "medium" {
		t.Errorf("priority = %q, want default medium", got.Priority)
	}
	if got.Description != "" || got.DueAt != nil {
		t.Errorf("new columns should be empty: %+v", got)
	}
	if got.UpdatedAt != got.CreatedAt {
		t.Errorf("updated_at = %d, want backfilled to created_at %d", got.UpdatedAt, got.CreatedAt)
	}
	if v := schemaVersion(t, db); v != len(migrations) {
		t.Errorf("user_version = %d, want %d", v, len(migrations))
	}
}

// ---------- unit: helpers & validators ----------

func TestBoolToInt(t *testing.T) {
	if boolToInt(true) != 1 || boolToInt(false) != 0 {
		t.Error("boolToInt mapping is wrong")
	}
}

func TestNullableInt(t *testing.T) {
	if got := nullableInt(nil); got != nil {
		t.Errorf("nullableInt(nil) = %v, want nil", got)
	}
	if got := nullableInt(i64(7)); got != int64(7) {
		t.Errorf("nullableInt(7) = %v, want 7", got)
	}
}

func TestEscapeLike(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain", "plain"},
		{"50%", `50\%`},
		{"a_b", `a\_b`},
		{`back\slash`, `back\\slash`},
		{`%_\`, `\%\_\\`},
		{"", ""},
	}
	for _, tc := range tests {
		if got := escapeLike(tc.in); got != tc.want {
			t.Errorf("escapeLike(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestListFilterWhere(t *testing.T) {
	yes := true

	clause, args := listFilter{}.where()
	if clause != "" || len(args) != 0 {
		t.Errorf("empty filter: clause = %q args = %v, want none", clause, args)
	}

	clause, args = listFilter{Done: &yes, Priority: "high", Query: "x", DueBefore: i64(1), DueAfter: i64(2)}.where()
	if !strings.HasPrefix(clause, " WHERE ") {
		t.Errorf("clause = %q, want WHERE prefix", clause)
	}
	// done, priority, 2x like, due_before, due_after
	if len(args) != 6 {
		t.Errorf("len(args) = %d, want 6", len(args))
	}
	if got := strings.Count(clause, "?"); got != len(args) {
		t.Errorf("placeholders = %d, args = %d; must match", got, len(args))
	}
}

func TestValidateTitle(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"simple", "hello", "hello", false},
		{"trimmed", "  hi  ", "hi", false},
		{"empty", "", "", true},
		{"whitespace", " \t\n ", "", true},
		{"max length", strings.Repeat("a", maxTitleLen), strings.Repeat("a", maxTitleLen), false},
		{"over max", strings.Repeat("a", maxTitleLen+1), "", true},
		{"multibyte at max", strings.Repeat("日", maxTitleLen), strings.Repeat("日", maxTitleLen), false},
		{"multibyte over max", strings.Repeat("日", maxTitleLen+1), "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, msg := validateTitle(tc.in)
			if (msg != "") != tc.wantErr {
				t.Fatalf("msg = %q, wantErr = %v", msg, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidateDescription(t *testing.T) {
	if got, msg := validateDescription("  hi  "); got != "hi" || msg != "" {
		t.Errorf("got (%q, %q), want (hi, \"\")", got, msg)
	}
	if got, msg := validateDescription(""); got != "" || msg != "" {
		t.Errorf("empty description should be allowed, got (%q, %q)", got, msg)
	}
	if _, msg := validateDescription(strings.Repeat("a", maxDescLen)); msg != "" {
		t.Errorf("max length rejected: %s", msg)
	}
	if _, msg := validateDescription(strings.Repeat("a", maxDescLen+1)); msg == "" {
		t.Error("over-length description accepted")
	}
}

func TestValidatePriority(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"low", "low", false},
		{"Medium", "medium", false},
		{"  HIGH  ", "high", false},
		{"", "", true},
		{"urgent", "", true},
		{"hi gh", "", true},
	}
	for _, tc := range tests {
		got, msg := validatePriority(tc.in)
		if (msg != "") != tc.wantErr || got != tc.want {
			t.Errorf("validatePriority(%q) = (%q, %q), want (%q, err=%v)", tc.in, got, msg, tc.want, tc.wantErr)
		}
	}
}

func TestValidateDue(t *testing.T) {
	if msg := validateDue(nil); msg != "" {
		t.Errorf("nil due should be valid, got %q", msg)
	}
	if msg := validateDue(i64(1)); msg != "" {
		t.Errorf("positive due should be valid, got %q", msg)
	}
	for _, bad := range []int64{0, -1, -1 << 40} {
		if msg := validateDue(i64(bad)); msg == "" {
			t.Errorf("validateDue(%d) accepted, want error", bad)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("DB_PATH", "")
	t.Setenv("ADDR", "")
	t.Setenv("CORS_ORIGIN", "")
	cfg := loadConfig()
	if cfg.DBPath != "tasks.db" || cfg.Addr != ":8080" || cfg.CORSOrigin != "" {
		t.Errorf("defaults = %+v", cfg)
	}

	t.Setenv("DB_PATH", "/tmp/x.db")
	t.Setenv("ADDR", ":9999")
	t.Setenv("CORS_ORIGIN", "https://app.example")
	cfg = loadConfig()
	if cfg.DBPath != "/tmp/x.db" || cfg.Addr != ":9999" || cfg.CORSOrigin != "https://app.example" {
		t.Errorf("overrides = %+v", cfg)
	}
}
