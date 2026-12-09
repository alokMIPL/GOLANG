package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxBodyBytes  = 64 << 10 // 64 KB: plenty for a title + done flag
	maxQueryRunes = 100
	maxOffset     = 1<<31 - 1 // keeps offset+limit far from integer overflow
	readyTimeout  = 2 * time.Second

	// retryAfterSeconds is a hint sent with 503 responses caused by timeouts.
	retryAfterSeconds = "1"
)

// ---------------------------------------------------------------------------
// Wiring
// ---------------------------------------------------------------------------

type api struct {
	store  TaskStore
	logger *slog.Logger
}

// newHandler assembles the full HTTP handler:
//
//	/healthz, /readyz  -> common middleware only (no auth, so probes work)
//	everything else    -> common middleware + bearer-token auth
func newHandler(store TaskStore, logger *slog.Logger, cfg config) http.Handler {
	a := &api{store: store, logger: logger}

	common := []func(http.Handler) http.Handler{
		requestID,
		logRequests(logger),
		recoverPanics(logger),
		cors(cfg.CORSOrigins),
		withTimeout(cfg.RequestTimeout),
	}

	open := chain(a.probeRoutes(), common...)

	// Clone before appending so the two chains never share a backing array.
	secured := chain(jsonRouterErrors(a.apiRoutes()),
		append(slices.Clone(common), requireToken(cfg.APIToken))...)

	top := http.NewServeMux()
	top.Handle("GET /healthz", open)
	top.Handle("GET /readyz", open)
	top.Handle("/", secured)
	return top
}

func (a *api) probeRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /readyz", a.ready)
	return mux
}

func (a *api) apiRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tasks", a.listTasks)
	mux.HandleFunc("POST /tasks", a.createTask)
	// More specific than /tasks/{id}, so the router prefers it.
	mux.HandleFunc("DELETE /tasks/completed", a.deleteCompleted)

	mux.HandleFunc("GET /tasks/{id}", withID(a.getTask))
	mux.HandleFunc("PUT /tasks/{id}", withID(a.replaceTask))
	mux.HandleFunc("PATCH /tasks/{id}", withID(a.patchTask))
	mux.HandleFunc("DELETE /tasks/{id}", withID(a.deleteTask))
	mux.HandleFunc("POST /tasks/{id}/toggle", withID(a.toggleTask))
	return mux
}

type captureWriter struct {
	header http.Header
	status int
}

func (c *captureWriter) Header() http.Header         { return c.header }
func (c *captureWriter) Write(b []byte) (int, error) { return len(b), nil }
func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func jsonRouterErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}

		rec := &captureWriter{header: http.Header{}}
		mux.ServeHTTP(rec, r)

		switch {
		case rec.status == http.StatusMethodNotAllowed:
			if allow := rec.header.Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow)
			}
			writeErrorRID(w, r, http.StatusMethodNotAllowed, "method not allowed")
		case rec.status >= 300 && rec.status < 400: // path-cleaning redirects
			if loc := rec.header.Get("Location"); loc != "" {
				w.Header().Set("Location", loc)
			}
			w.WriteHeader(rec.status)
		default:
			writeErrorRID(w, r, http.StatusNotFound, "not found")
		}
	})
}

type errorResponse struct {
	Error     string `json:"error"`
	RequestID string `json:"request_id,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	buf, err := json.Marshal(data)

	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store") // task data is per-token and mutable
	h.Set("X-Content-Type-Options", "nosniff")

	if err != nil {
		slog.Error("marshal response failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal server error"}` + "\n"))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(buf, '\n'))
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func writeErrorRID(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, status, errorResponse{
		Error:     msg,
		RequestID: requestIDFrom(r.Context()),
	})
}

// fail maps store errors onto HTTP responses and logs unexpected ones.
func (a *api) fail(w http.ResponseWriter, r *http.Request, op string, err error) {
	reqID := requestIDFrom(r.Context())

	switch {
	case errors.Is(err, errNotFound):
		writeErrorRID(w, r, http.StatusNotFound, "task not found")

	case errors.Is(err, errEmptyTitle), errors.Is(err, errTitleTooLong):
		// These messages are written by us and safe to show to clients.
		writeErrorRID(w, r, http.StatusBadRequest, err.Error())

	case errors.Is(err, context.DeadlineExceeded):
		a.logger.Warn(op+" timed out", "request_id", reqID)
		w.Header().Set("Retry-After", retryAfterSeconds)
		writeErrorRID(w, r, http.StatusServiceUnavailable, "request timed out")

	case errors.Is(err, context.Canceled):
		a.logger.Debug(op+" canceled", "request_id", reqID)
		writeErrorRID(w, r, http.StatusServiceUnavailable, "request canceled")

	default:
		a.logger.Error(op+" failed", "request_id", reqID, "error", err)
		writeErrorRID(w, r, http.StatusInternalServerError, "internal server error")
	}
}

type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return e.Msg }

// respondDecodeError writes the status carried by a decodeJSON error.
func respondDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		writeErrorRID(w, r, ae.Status, ae.Msg)
		return

	}
	writeErrorRID(w, r, http.StatusBadRequest, "invalid JSON body")
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return &apiError{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return classifyDecodeError(err)
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return classifyDecodeError(err)
		}
		return &apiError{http.StatusBadRequest, "body must contain a single JSON value"}
	}
	return nil
}

func classifyDecodeError(err error) error {
	var (
		maxErr *http.MaxBytesError
		synErr *json.SyntaxError
		typErr *json.UnmarshalTypeError
	)
	switch {
	case errors.As(err, &maxErr):
		return &apiError{http.StatusRequestEntityTooLarge, "request body too large"}
	case errors.Is(err, io.EOF):
		return &apiError{http.StatusBadRequest, "request body must not be empty"}
	case errors.As(err, &synErr), errors.Is(err, io.ErrUnexpectedEOF):
		return &apiError{http.StatusBadRequest, "malformed JSON"}
	case errors.As(err, &typErr):
		if typErr.Field == "" { // e.g. body is `[]` or `"str"`
			return &apiError{http.StatusBadRequest, "request body must be a JSON object"}
		}
		return &apiError{http.StatusBadRequest, fmt.Sprintf("field %q has the wrong type", typErr.Field)}
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		// Safe and useful to echo, e.g. `json: unknown field "x"`.
		return &apiError{http.StatusBadRequest, err.Error()}
	default:
		// Anything else (e.g. a broken connection mid-read): don't leak internals.
		return &apiError{http.StatusBadRequest, "invalid JSON body"}
	}
}

type taskBody struct {
	Title *string `json:"title"`
	Done  *bool   `json:"done"`
}

func decodeTaskBody(w http.ResponseWriter, r *http.Request) (taskBody, bool) {
	var body taskBody
	if err := decodeJSON(w, r, &body); err != nil {
		respondDecodeError(w, r, err)
		return taskBody{}, false
	}
	return body, true
}

func parseID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid task id")
	}
	return id, nil
}

func withID(h func(w http.ResponseWriter, r *http.Request, id int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseID(r)
		if err != nil {
			writeErrorRID(w, r, http.StatusBadRequest, err.Error())
			return
		}
		h(w, r, id)
	}
}

func parseBoolParam(name, v string) (*bool, error) {
	if v == "" {
		return nil, nil
	}
	var b bool
	switch strings.ToLower(v) {
	case "true":
		b = true
	case "false":
		b = false
	default:
		return nil, fmt.Errorf("%s must be true or false", name)
	}
	return &b, nil
}

func parseIntParam(name, v string, lo, hi int) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be between %d and %d", name, lo, hi)
	}
	return n, nil
}

func parseListParams(q url.Values) (ListParams, error) {
	p := ListParams{Limit: defaultLimit}
	var err error

	if p.Done, err = parseBoolParam("done", q.Get("done")); err != nil {
		return p, err
	}
	if v := q.Get("limit"); v != "" {
		if p.Limit, err = parseIntParam("limit", v, 1, maxLimit); err != nil {
			return p, err
		}
	}
	if v := q.Get("offset"); v != "" {
		if p.Offset, err = parseIntParam("offset", v, 0, maxOffset); err != nil {
			return p, err
		}
	}

	switch strings.ToLower(q.Get("order")) {
	case "", "asc":
	case "desc":
		p.Desc = true
	default:
		return p, errors.New("order must be asc or desc")
	}

	p.Query = strings.TrimSpace(q.Get("q"))
	if utf8.RuneCountInString(p.Query) > maxQueryRunes {
		return p, fmt.Errorf("q must be at most %d characters", maxQueryRunes)
	}
	return p, nil
}

func pageLinks(r *http.Request, p ListParams, total int) string {
	if total == 0 {
		return ""
	}

	var links []string
	add := func(offset int, rel string) {
		q := r.URL.Query()
		q.Set("limit", strconv.Itoa(p.Limit))
		q.Set("offset", strconv.Itoa(offset))
		u := url.URL{Path: r.URL.Path, RawQuery: q.Encode()}
		links = append(links, fmt.Sprintf("<%s>; rel=%q", u.String(), rel))
	}

	lastOffset := (total - 1) / p.Limit * p.Limit

	if p.Offset > 0 {
		// Clamp so "prev" is still valid when the caller paged past the end.
		prev := min(max(p.Offset-p.Limit, 0), lastOffset)
		add(0, "first")
		add(prev, "prev")
	}
	if next := p.Offset + p.Limit; next < total {
		add(next, "next")
		add(lastOffset, "last")
	}
	return strings.Join(links, ", ")
}

func (a *api) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GET /readyz: the process can serve traffic (the database answers).
func (a *api) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()

	if err := a.store.Ping(ctx); err != nil {
		a.logger.Warn("readiness check failed",
			"request_id", requestIDFrom(r.Context()), "error", err)
		writeErrorRID(w, r, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}


type listResponse struct {
	Data    []Task `json:"data"`
	Total   int    `json:"total"`
	Limit   int    `json:"limit"`
	Offset  int    `json:"offset"`
	HasMore bool   `json:"has_more"`
}

// GET /tasks?done=&q=&order=&limit=&offset=
func (a *api) listTasks(w http.ResponseWriter, r *http.Request) {
	params, err := parseListParams(r.URL.Query())
	if err != nil {
		writeErrorRID(w, r, http.StatusBadRequest, err.Error())
		return
	}

	tasks, total, err := a.store.List(r.Context(), params)
	if err != nil {
		a.fail(w, r, "list tasks", err)
		return
	}
	if tasks == nil {
		tasks = []Task{} // encode as [] rather than null
	}

	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	if link := pageLinks(r, params, total); link != "" {
		w.Header().Set("Link", link)
	}
	writeJSON(w, http.StatusOK, listResponse{
		Data:    tasks,
		Total:   total,
		Limit:   params.Limit,
		Offset:  params.Offset,
		HasMore: params.Offset+len(tasks) < total,
	})
}

// POST /tasks
func (a *api) createTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		respondDecodeError(w, r, err)
		return
	}

	task, err := a.store.Create(r.Context(), body.Title)
	if err != nil {
		a.fail(w, r, "create task", err)
		return
	}
	w.Header().Set("Location", "/tasks/"+strconv.FormatInt(task.ID, 10))
	writeJSON(w, http.StatusCreated, task)
}

// DELETE /tasks/completed
func (a *api) deleteCompleted(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.DeleteCompleted(r.Context())
	if err != nil {
		a.fail(w, r, "delete completed tasks", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": n})
}

// GET /tasks/{id}
func (a *api) getTask(w http.ResponseWriter, r *http.Request, id int64) {
	task, err := a.store.Get(r.Context(), id)
	if err != nil {
		a.fail(w, r, "get task", err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// PUT /tasks/{id}: full replacement; both fields are required.
func (a *api) replaceTask(w http.ResponseWriter, r *http.Request, id int64) {
	body, ok := decodeTaskBody(w, r)
	if !ok {
		return
	}
	if body.Title == nil || body.Done == nil {
		writeErrorRID(w, r, http.StatusBadRequest,
			"PUT requires both title and done (use PATCH for partial updates)")
		return
	}

	task, err := a.store.Replace(r.Context(), id, *body.Title, *body.Done)
	if err != nil {
		a.fail(w, r, "replace task", err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// PATCH /tasks/{id}: partial update; at least one field is required.
func (a *api) patchTask(w http.ResponseWriter, r *http.Request, id int64) {
	body, ok := decodeTaskBody(w, r)
	if !ok {
		return
	}

	patch := TaskPatch{Title: body.Title, Done: body.Done}
	if patch.isEmpty() {
		writeErrorRID(w, r, http.StatusBadRequest, "provide at least one of: title, done")
		return
	}

	task, err := a.store.Patch(r.Context(), id, patch)
	if err != nil {
		a.fail(w, r, "patch task", err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// POST /tasks/{id}/toggle
func (a *api) toggleTask(w http.ResponseWriter, r *http.Request, id int64) {
	task, err := a.store.Toggle(r.Context(), id)
	if err != nil {
		a.fail(w, r, "toggle task", err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// DELETE /tasks/{id}
func (a *api) deleteTask(w http.ResponseWriter, r *http.Request, id int64) {
	if err := a.store.Delete(r.Context(), id); err != nil {
		a.fail(w, r, "delete task", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
