package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseListParams(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr bool
		check   func(t *testing.T, p ListParams)
	}{
		{"defaults", "", false, func(t *testing.T, p ListParams) {
			if p.Limit != defaultLimit || p.Offset != 0 || p.Desc || p.Done != nil || p.Query != "" {
				t.Errorf("unexpected defaults: %+v", p)
			}
		}},
		{"done true", "done=true", false, func(t *testing.T, p ListParams) {
			if p.Done == nil || !*p.Done {
				t.Errorf("Done = %v, want true", p.Done)
			}
		}},
		{"done false mixed case", "done=False", false, func(t *testing.T, p ListParams) {
			if p.Done == nil || *p.Done {
				t.Errorf("Done = %v, want false", p.Done)
			}
		}},
		{"done rejects 1", "done=1", true, nil},
		{"limit zero", "limit=0", true, nil},
		{"limit too big", "limit=" + strings.Repeat("9", 12), true, nil},
		{"limit not a number", "limit=abc", true, nil},
		{"offset negative", "offset=-1", true, nil},
		{"order desc", "order=DESC", false, func(t *testing.T, p ListParams) {
			if !p.Desc {
				t.Error("Desc = false, want true")
			}
		}},
		{"order invalid", "order=sideways", true, nil},
		{"query trimmed", "q=+milk+", false, func(t *testing.T, p ListParams) {
			if p.Query != "milk" {
				t.Errorf("Query = %q, want %q", p.Query, "milk")
			}
		}},
		{"query too long", "q=" + strings.Repeat("x", maxQueryRunes+1), true, nil},
		{"query counts runes not bytes", "q=" + strings.Repeat("é", maxQueryRunes), false, nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatalf("bad test query: %v", err)
			}
			p, err := parseListParams(q)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.check != nil && err == nil {
				tc.check(t, p)
			}
		})
	}
}

func TestParseID(t *testing.T) {
	tests := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{"1", 1, false},
		{"9223372036854775807", 9223372036854775807, false},
		{"0", 0, true},
		{"-5", 0, true},
		{"abc", 0, true},
		{"1.5", 0, true},
		{"9223372036854775808", 0, true}, // overflows int64
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/tasks/x", nil)
			r.SetPathValue("id", tc.raw)
			got, err := parseID(r)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("parseID(%q) = %d, %v; want %d, wantErr=%v", tc.raw, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Title string `json:"title"`
	}
	tests := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int // 0 means success
	}{
		{"ok", "application/json", `{"title":"x"}`, 0},
		{"ok with charset", "application/json; charset=utf-8", `{"title":"x"}`, 0},
		{"missing content type", "", `{"title":"x"}`, http.StatusUnsupportedMediaType},
		{"wrong content type", "text/plain", `{"title":"x"}`, http.StatusUnsupportedMediaType},
		{"empty body", "application/json", ``, http.StatusBadRequest},
		{"truncated", "application/json", `{"title":`, http.StatusBadRequest},
		{"unknown field", "application/json", `{"nope":1}`, http.StatusBadRequest},
		{"wrong field type", "application/json", `{"title":5}`, http.StatusBadRequest},
		{"array body", "application/json", `[]`, http.StatusBadRequest},
		{"trailing value", "application/json", `{"title":"x"} {}`, http.StatusBadRequest},
		{"too large", "application/json", `{"title":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(tc.body))
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			w := httptest.NewRecorder()

			var dst payload
			err := decodeJSON(w, r, &dst)

			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if dst.Title != "x" {
					t.Errorf("Title = %q, want %q", dst.Title, "x")
				}
				return
			}
			var ae *apiError
			if !errors.As(err, &ae) {
				t.Fatalf("err = %v, want *apiError", err)
			}
			if ae.Status != tc.wantStatus {
				t.Errorf("status = %d (%q), want %d", ae.Status, ae.Msg, tc.wantStatus)
			}
		})
	}
}

func TestJSONRouterErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tasks", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := jsonRouterErrors(mux)

	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantAllow  bool
	}{
		{"matched route", http.MethodGet, "/tasks", http.StatusOK, false},
		{"unknown path", http.MethodGet, "/nope", http.StatusNotFound, false},
		{"wrong method", http.MethodPost, "/tasks", http.StatusMethodNotAllowed, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusOK {
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", ct)
				}
				if !strings.Contains(w.Body.String(), `"error"`) {
					t.Errorf("body = %q, want JSON error object", w.Body.String())
				}
			}
			if got := w.Header().Get("Allow") != ""; got != tc.wantAllow {
				t.Errorf("Allow header present = %v, want %v", got, tc.wantAllow)
			}
		})
	}
}

func TestPageLinks(t *testing.T) {
	tests := []struct {
		name         string
		url          string
		params       ListParams
		total        int
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:         "first page has only next",
			url:          "/tasks?done=true",
			params:       ListParams{Limit: 10, Offset: 0},
			total:        25,
			wantContains: []string{`rel="next"`, "offset=10", "done=true"},
			wantAbsent:   []string{`rel="prev"`},
		},
		{
			name:         "middle page has both",
			url:          "/tasks",
			params:       ListParams{Limit: 10, Offset: 10},
			total:        35,
			wantContains: []string{`rel="next"`, `rel="prev"`, "offset=20", "offset=0"},
		},
		{
			name:         "prev offset clamps at zero",
			url:          "/tasks",
			params:       ListParams{Limit: 10, Offset: 4},
			total:        8,
			wantContains: []string{`rel="prev"`, "offset=0"},
			wantAbsent:   []string{`rel="next"`},
		},
		{
			name:       "single page has no links",
			url:        "/tasks",
			params:     ListParams{Limit: 10, Offset: 0},
			total:      3,
			wantAbsent: []string{"rel="},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.url, nil)
			got := pageLinks(r, tc.params, tc.total)
			for _, s := range tc.wantContains {
				if !strings.Contains(got, s) {
					t.Errorf("Link %q missing %q", got, s)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(got, s) {
					t.Errorf("Link %q unexpectedly contains %q", got, s)
				}
			}
		})
	}
}
