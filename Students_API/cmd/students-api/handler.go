package notes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

const (
	userAlice = "alice"
	userBob   = "bob"

	// A syntactically valid ObjectID that no test ever creates.
	missingNotePath = "/notes/000000000000000000000000"
)

// ---- helpers --------------------------------------------------------------

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestAPI(tb testing.TB) http.Handler {
	tb.Helper()
	h := NewHandler(newTestService(), quietLogger())
	return Chain(h.Routes(), HeaderUserAuth("X-User-ID"))
}

// do performs a request against h. An empty user means "unauthenticated" and
// an empty body means "no body".
func do(tb testing.TB, h http.Handler, method, target, user, body string) *httptest.ResponseRecorder {
	tb.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	if user != "" {
		req.Header.Set("X-User-ID", user)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// doJSON is like do but marshals v as the request body, which avoids
// hand-escaping JSON in test tables.
func doJSON(tb testing.TB, h http.Handler, method, target, user string, v any) *httptest.ResponseRecorder {
	tb.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		tb.Fatalf("encode request body: %v", err)
	}
	return do(tb, h, method, target, user, buf.String())
}

func decodeBody[T any](tb testing.TB, rec *httptest.ResponseRecorder) T {
	tb.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		tb.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return v
}

func wantStatus(tb testing.TB, rec *httptest.ResponseRecorder, want int) {
	tb.Helper()
	if rec.Code != want {
		tb.Fatalf("status = %d, want %d; body = %s", rec.Code, want, rec.Body.String())
	}
}

func assertEqual[T any](tb testing.TB, name string, got, want T) {
	tb.Helper()
	if !reflect.DeepEqual(got, want) {
		tb.Errorf("%s = %#v, want %#v", name, got, want)
	}
}

// createNote POSTs a note as user, asserts 201 and returns the created note.
func createNote(tb testing.TB, api http.Handler, user string, in map[string]any) Note {
	tb.Helper()
	rec := doJSON(tb, api, http.MethodPost, "/notes", user, in)
	wantStatus(tb, rec, http.StatusCreated)
	return decodeBody[Note](tb, rec)
}

func notePath(n Note) string { return "/notes/" + n.ID.Hex() }

func getNote(tb testing.TB, api http.Handler, user string, n Note) Note {
	tb.Helper()
	rec := do(tb, api, http.MethodGet, notePath(n), user, "")
	wantStatus(tb, rec, http.StatusOK)
	return decodeBody[Note](tb, rec)
}

func listNotes(tb testing.TB, api http.Handler, user, query string) ListResult {
	tb.Helper()
	target := "/notes"
	if query != "" {
		target += "?" + query
	}
	rec := do(tb, api, http.MethodGet, target, user, "")
	wantStatus(tb, rec, http.StatusOK)
	return decodeBody[ListResult](tb, rec)
}

// ---- CRUD tests -----------------------------------------------------------

func TestHTTPLifecycle(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	rec := do(t, api, http.MethodPost, "/notes", userAlice, `{"title":"Hello","tags":["A","a"]}`)
	wantStatus(t, rec, http.StatusCreated)
	created := decodeBody[Note](t, rec)
	path := notePath(created)

	if loc := rec.Header().Get("Location"); loc != path {
		t.Errorf("Location = %q, want %q", loc, path)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	assertEqual(t, "tags", created.Tags, []string{"a"})

	got := getNote(t, api, userAlice, created)
	assertEqual(t, "fetched title", got.Title, "Hello")

	rec = do(t, api, http.MethodPatch, path, userAlice, `{"content":"body","pinned":true}`)
	wantStatus(t, rec, http.StatusOK)
	patched := decodeBody[Note](t, rec)
	if patched.Content != "body" || !patched.Pinned || patched.Title != "Hello" {
		t.Errorf("unexpected patched note: %+v", patched)
	}

	rec = do(t, api, http.MethodDelete, path+"/pin", userAlice, "")
	wantStatus(t, rec, http.StatusOK)
	if decodeBody[Note](t, rec).Pinned {
		t.Error("note should be unpinned")
	}

	rec = do(t, api, http.MethodPut, path+"/pin", userAlice, "")
	wantStatus(t, rec, http.StatusOK)
	if !decodeBody[Note](t, rec).Pinned {
		t.Error("note should be pinned")
	}

	wantStatus(t, do(t, api, http.MethodDelete, path, userAlice, ""), http.StatusNoContent)
	wantStatus(t, do(t, api, http.MethodGet, path, userAlice, ""), http.StatusNotFound)
}

func TestHTTPPatchOnlyChangesSuppliedFields(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	n := createNote(t, api, userAlice, map[string]any{
		"title":   "Original",
		"content": "keep me",
		"tags":    []string{"x"},
	})

	rec := doJSON(t, api, http.MethodPatch, notePath(n), userAlice, map[string]any{"title": "Renamed"})
	wantStatus(t, rec, http.StatusOK)

	got := decodeBody[Note](t, rec)
	assertEqual(t, "title", got.Title, "Renamed")
	assertEqual(t, "content", got.Content, "keep me")
	assertEqual(t, "tags", got.Tags, []string{"x"})
	if got.Pinned {
		t.Error("an unrelated patch must not pin the note")
	}
}

func TestHTTPPinIsIdempotent(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)
	n := createNote(t, api, userAlice, map[string]any{"title": "pin me"})
	path := notePath(n) + "/pin"

	tests := []struct {
		method     string
		wantPinned bool
	}{
		{http.MethodPut, true},
		{http.MethodPut, true},
		{http.MethodDelete, false},
		{http.MethodDelete, false},
	}
	for i, tc := range tests {
		rec := do(t, api, tc.method, path, userAlice, "")
		wantStatus(t, rec, http.StatusOK)
		if got := decodeBody[Note](t, rec).Pinned; got != tc.wantPinned {
			t.Fatalf("step %d: %s %s: pinned = %v, want %v", i, tc.method, path, got, tc.wantPinned)
		}
	}
}

func TestHTTPDeleteTwiceReturnsNotFound(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)
	n := createNote(t, api, userAlice, map[string]any{"title": "once"})

	wantStatus(t, do(t, api, http.MethodDelete, notePath(n), userAlice, ""), http.StatusNoContent)
	wantStatus(t, do(t, api, http.MethodDelete, notePath(n), userAlice, ""), http.StatusNotFound)
}

func TestHTTPUnknownIDReturnsNotFound(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	tests := []struct {
		method, path, body string
	}{
		{http.MethodGet, missingNotePath, ""},
		{http.MethodPatch, missingNotePath, `{"title":"x"}`},
		{http.MethodDelete, missingNotePath, ""},
		{http.MethodPut, missingNotePath + "/pin", ""},
		{http.MethodDelete, missingNotePath + "/pin", ""},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			wantStatus(t, do(t, api, tc.method, tc.path, userAlice, tc.body), http.StatusNotFound)
		})
	}
}

func TestHTTPMalformedIDReturnsBadRequest(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	tests := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/notes/zzz", ""},
		{http.MethodPatch, "/notes/zzz", `{"title":"x"}`},
		{http.MethodDelete, "/notes/zzz", ""},
		{http.MethodPut, "/notes/zzz/pin", ""},
		{http.MethodDelete, "/notes/zzz/pin", ""},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			wantStatus(t, do(t, api, tc.method, tc.path, userAlice, tc.body), http.StatusBadRequest)
		})
	}
}

// ---- validation -----------------------------------------------------------

func TestHTTPValidationReturns422WithFields(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	tests := []struct {
		name      string
		body      string
		wantField string
	}{
		{"blank title", `{"title":"   ","tags":["ok"]}`, "title"},
		{"empty title", `{"title":""}`, "title"},
		{"missing title", `{"content":"no title here"}`, "title"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := do(t, api, http.MethodPost, "/notes", userAlice, tc.body)
			wantStatus(t, rec, http.StatusUnprocessableEntity)

			body := decodeBody[errorBody](t, rec)
			if len(body.Fields) != 1 || body.Fields[0].Field != tc.wantField {
				t.Fatalf("unexpected fields: %+v", body.Fields)
			}
		})
	}
}

func TestHTTPPatchValidationLeavesNoteUntouched(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)
	n := createNote(t, api, userAlice, map[string]any{"title": "Hello"})

	rec := doJSON(t, api, http.MethodPatch, notePath(n), userAlice, map[string]any{"title": "   "})
	wantStatus(t, rec, http.StatusUnprocessableEntity)

	assertEqual(t, "title after rejected patch", getNote(t, api, userAlice, n).Title, "Hello")
}

func TestHTTPRejectsBadBodies(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	tests := []struct {
		name string
		body string
		want int
	}{
		{"empty", "", http.StatusBadRequest},
		{"malformed", `{`, http.StatusBadRequest},
		{"unknown field", `{"title":"x","bogus":1}`, http.StatusBadRequest},
		{"trailing data", `{"title":"x"}{"title":"y"}`, http.StatusBadRequest},
		{"wrong type", `{"title":5}`, http.StatusBadRequest},
		{"array instead of object", `[]`, http.StatusBadRequest},
		{"bare string", `"hello"`, http.StatusBadRequest},
		{"tags wrong type", `{"title":"x","tags":"a"}`, http.StatusBadRequest},
		{"too large", `{"title":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantStatus(t, do(t, api, http.MethodPost, "/notes", userAlice, tc.body), tc.want)
		})
	}
}

func TestHTTPEmptyUpdateIsRejected(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)
	n := createNote(t, api, userAlice, map[string]any{"title": "x"})

	wantStatus(t, do(t, api, http.MethodPatch, notePath(n), userAlice, `{}`), http.StatusBadRequest)
}

// ---- authentication and tenancy -------------------------------------------

func TestHTTPRequiresAuthentication(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)
	n := createNote(t, api, userAlice, map[string]any{"title": "secret"})
	path := notePath(n)

	tests := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/notes", ""},
		{http.MethodPost, "/notes", `{"title":"x"}`},
		{http.MethodGet, path, ""},
		{http.MethodPatch, path, `{"pinned":true}`},
		{http.MethodDelete, path, ""},
		{http.MethodPut, path + "/pin", ""},
		{http.MethodDelete, path + "/pin", ""},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			wantStatus(t, do(t, api, tc.method, tc.path, "", tc.body), http.StatusUnauthorized)
		})
	}

	// The rejected requests must not have changed anything.
	got := getNote(t, api, userAlice, n)
	if got.Pinned {
		t.Error("unauthenticated pin must not take effect")
	}
}

func TestHTTPTenantIsolation(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	n := createNote(t, api, userAlice, map[string]any{"title": "private"})
	path := notePath(n)

	tests := []struct {
		method, path, body string
	}{
		{http.MethodGet, path, ""},
		{http.MethodPatch, path, `{"pinned":true}`},
		{http.MethodDelete, path, ""},
		{http.MethodPut, path + "/pin", ""},
		{http.MethodDelete, path + "/pin", ""},
	}
	for _, tc := range tests {
		wantStatus(t, do(t, api, tc.method, tc.path, userBob, tc.body), http.StatusNotFound)
	}

	if list := listNotes(t, api, userBob, ""); list.Total != 0 {
		t.Errorf("bob should see no notes, got %d", list.Total)
	}

	// Alice's note must be exactly as she left it.
	got := getNote(t, api, userAlice, n)
	if got.Pinned || got.Title != "private" {
		t.Errorf("alice's note was modified by another tenant: %+v", got)
	}
}

func TestHTTPUsersCanUseTheSameTitles(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	a := createNote(t, api, userAlice, map[string]any{"title": "Groceries"})
	b := createNote(t, api, userBob, map[string]any{"title": "Groceries"})

	if a.ID == b.ID {
		t.Fatal("different users' notes must have different IDs")
	}
	assertEqual(t, "alice total", listNotes(t, api, userAlice, "").Total, 1)
	assertEqual(t, "bob total", listNotes(t, api, userBob, "").Total, 1)
}

// ---- listing, pagination, search ------------------------------------------

func TestHTTPListParamsAndSearch(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	for _, body := range []string{
		`{"title":"Buy milk","tags":["home"]}`,
		`{"title":"Ideas","content":"oat MILK?","tags":["home","blog"]}`,
		`{"title":"Taxes"}`,
	} {
		wantStatus(t, do(t, api, http.MethodPost, "/notes", userAlice, body), http.StatusCreated)
	}

	wantStatus(t, do(t, api, http.MethodGet, "/notes?limit=abc", userAlice, ""), http.StatusUnprocessableEntity)
	wantStatus(t, do(t, api, http.MethodGet, "/notes?offset=x", userAlice, ""), http.StatusUnprocessableEntity)

	page := listNotes(t, api, userAlice, "limit=2")
	if len(page.Notes) != 2 || page.Total != 3 || !page.HasMore {
		t.Errorf("unexpected page: %+v", page)
	}

	tests := []struct {
		name      string
		query     string
		wantTotal int
	}{
		{"tag filter is case-insensitive", "tag=Blog", 1},
		{"tag shared by two notes", "tag=home", 2},
		{"unknown tag", "tag=nope", 0},
		{"search matches title and content", "q=milk", 2},
		{"search is case-insensitive", "q=MILK", 2},
		{"search with no match", "q=zebra", 0},
		{"search and tag combine", "q=milk&tag=blog", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertEqual(t, "total", listNotes(t, api, userAlice, tc.query).Total, tc.wantTotal)
		})
	}
}

func TestHTTPPaginationWalksAllNotes(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	const total = 5
	for i := 0; i < total; i++ {
		createNote(t, api, userAlice, map[string]any{"title": fmt.Sprintf("note %d", i)})
	}

	tests := []struct {
		query       string
		wantLen     int
		wantHasMore bool
	}{
		{"limit=2&offset=0", 2, true},
		{"limit=2&offset=2", 2, true},
		{"limit=2&offset=4", 1, false},
		{"limit=5&offset=0", 5, false},
		{"limit=2&offset=50", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			page := listNotes(t, api, userAlice, tc.query)
			assertEqual(t, "len(notes)", len(page.Notes), tc.wantLen)
			assertEqual(t, "total", page.Total, total)
			assertEqual(t, "has_more", page.HasMore, tc.wantHasMore)
		})
	}

	// Paging through the collection must visit every note exactly once.
	seen := map[string]bool{}
	for offset := 0; offset < total; offset += 2 {
		page := listNotes(t, api, userAlice, fmt.Sprintf("limit=2&offset=%d", offset))
		for _, n := range page.Notes {
			id := n.ID.Hex()
			if seen[id] {
				t.Errorf("note %s appeared on more than one page", id)
			}
			seen[id] = true
		}
	}
	assertEqual(t, "distinct notes seen", len(seen), total)
}

func TestHTTPDeletedNotesLeaveTheList(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	keep := createNote(t, api, userAlice, map[string]any{"title": "keep"})
	drop := createNote(t, api, userAlice, map[string]any{"title": "drop"})

	wantStatus(t, do(t, api, http.MethodDelete, notePath(drop), userAlice, ""), http.StatusNoContent)

	list := listNotes(t, api, userAlice, "")
	assertEqual(t, "total", list.Total, 1)
	if len(list.Notes) != 1 || list.Notes[0].ID != keep.ID {
		t.Errorf("unexpected list after delete: %+v", list.Notes)
	}
}

func TestHTTPMethodNotAllowed(t *testing.T) {
	t.Parallel()
	api := newTestAPI(t)

	tests := []struct {
		method, path, body string
	}{
		{http.MethodPut, "/notes", `{"title":"x"}`},
		{http.MethodDelete, "/notes", ""},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			wantStatus(t, do(t, api, tc.method, tc.path, userAlice, tc.body), http.StatusMethodNotAllowed)
		})
	}
}

// ---- middleware tests -----------------------------------------------------

func TestChainOrder(t *testing.T) {
	t.Parallel()
	var order []string
	mark := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		order = append(order, "handler")
	}), mark("A"), mark("B"), mark("C"))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	assertEqual(t, "order", order, []string{"A", "B", "C", "handler"})
}

func TestChainWithoutMiddlewareCallsHandler(t *testing.T) {
	t.Parallel()
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	wantStatus(t, rec, http.StatusTeapot)
}

func TestChainMiddlewareCanShortCircuit(t *testing.T) {
	t.Parallel()
	called := false
	deny := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
	}
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), deny)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	wantStatus(t, rec, http.StatusForbidden)
	if called {
		t.Error("handler must not run when a middleware short-circuits")
	}
}

func TestRecovererReturns500(t *testing.T) {
	t.Parallel()
	quiet := quietLogger()
	h := Chain(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		RequestLogger(quiet), Recoverer(quiet),
	)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	wantStatus(t, rec, http.StatusInternalServerError)
	if strings.Contains(rec.Body.String(), "boom") {
		t.Error("panic value must not leak to the client")
	}
}

func TestRecovererDoesNotInterfereWithNormalResponses(t *testing.T) {
	t.Parallel()
	quiet := quietLogger()
	h := Recoverer(quiet)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "fine")
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	wantStatus(t, rec, http.StatusAccepted)
	assertEqual(t, "body", rec.Body.String(), "fine")
}

func TestRecovererKeepsServingAfterPanic(t *testing.T) {
	t.Parallel()
	quiet := quietLogger()
	h := Recoverer(quiet)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panic" {
			panic("boom")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	wantStatus(t, serve(h, "/panic"), http.StatusInternalServerError)
	wantStatus(t, serve(h, "/ok"), http.StatusNoContent)
}

func serve(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	return rec
}

func TestRequestIDPropagation(t *testing.T) {
	t.Parallel()
	h := RequestLogger(quietLogger())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// A sane incoming ID is echoed back.
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", "abc-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assertEqual(t, "X-Request-ID", rec.Header().Get("X-Request-ID"), "abc-123")

	// An unsafe one is replaced with a generated ID.
	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", "bad id\nwith newline")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got == "" || strings.ContainsAny(got, " \n") {
		t.Errorf("unsafe request id was not replaced: %q", got)
	}
}

func TestRequestIDGeneratedWhenAbsent(t *testing.T) {
	t.Parallel()
	h := RequestLogger(quietLogger())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	first := serve(h, "/").Header().Get("X-Request-ID")
	second := serve(h, "/").Header().Get("X-Request-ID")

	if first == "" || second == "" {
		t.Fatalf("expected generated IDs, got %q and %q", first, second)
	}
	if first == second {
		t.Errorf("generated request IDs must be unique, got %q twice", first)
	}
}

func TestHeaderUserAuthHonoursConfiguredHeader(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := Chain(ok, HeaderUserAuth("X-Custom-User"))

	// Missing header: rejected.
	wantStatus(t, serve(h, "/"), http.StatusUnauthorized)

	// A different header than the configured one does not authenticate.
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-User-ID", "alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, http.StatusUnauthorized)

	// The configured header does.
	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Custom-User", "alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantStatus(t, rec, http.StatusOK)
}

// ---- fuzzing and benchmarks -----------------------------------------------

// FuzzRequestIDIsSanitised checks that whatever a client sends, the ID that
// comes back is non-empty and contains no whitespace or control characters
// (which would enable header/log injection).
func FuzzRequestIDIsSanitised(f *testing.F) {
	for _, seed := range []string{
		"abc-123",
		"",
		"bad id\nwith newline",
		"tab\there",
		"carriage\rreturn",
		"\x00\x01\x02",
		strings.Repeat("x", 4096),
	} {
		f.Add(seed)
	}

	h := RequestLogger(quietLogger())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	f.Fuzz(func(t *testing.T, id string) {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("X-Request-ID", id)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		got := rec.Header().Get("X-Request-ID")
		if got == "" {
			t.Fatalf("empty request id for input %q", id)
		}
		for _, r := range got {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				t.Fatalf("unsafe rune %q in request id %q (input %q)", r, got, id)
			}
		}
	})
}

func BenchmarkHTTPCreateNote(b *testing.B) {
	api := newTestAPI(b)
	body := `{"title":"bench","content":"some content","tags":["a","b","c"]}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := do(b, api, http.MethodPost, "/notes", userAlice, body)
		if rec.Code != http.StatusCreated {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}

func BenchmarkHTTPListNotes(b *testing.B) {
	api := newTestAPI(b)
	for i := 0; i < 100; i++ {
		createNote(b, api, userAlice, map[string]any{"title": fmt.Sprintf("note %d", i)})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := do(b, api, http.MethodGet, "/notes?limit=20", userAlice, "")
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}
