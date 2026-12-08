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
		{"done true upper case", "done=TRUE", false, func(t *testing.T, p ListParams) {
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
		{"done rejects 0", "done=0", true, nil},
		{"done rejects yes", "done=yes", true, nil},

		{"limit one", "limit=1", false, func(t *testing.T, p ListParams) {
			if p.Limit != 1 {
				t.Errorf("Limit = %d, want 1", p.Limit)
			}
		}},
		{"limit zero", "limit=0", true, nil},
		{"limit negative", "limit=-1", true, nil},
		{"limit too big", "limit=" + strings.Repeat("9", 12), true, nil},
		{"limit not a number", "limit=abc", true, nil},
		{"limit decimal", "limit=1.5", true, nil},

		// offset
		{"offset zero", "offset=0", false, func(t *testing.T, p ListParams) {
			if p.Offset != 0 {
				t.Errorf("Offset = %d, want 0", p.Offset)
			}
		}},
		{"offset positive", "offset=5", false, func(t *testing.T, p ListParams) {
			if p.Offset != 5 {
				t.Errorf("Offset = %d, want 5", p.Offset)
			}
		}},
		{"offset negative", "offset=-1", true, nil},
		{"offset not a number", "offset=abc", true, nil},

		// order
		{"order asc", "order=asc", false, func(t *testing.T, p ListParams) {
			if p.Desc {
				t.Error("Desc = true, want false")
			}
		}},
		{"order desc lower", "order=desc", false, func(t *testing.T, p ListParams) {
			if !p.Desc {
				t.Error("Desc = false, want true")
			}
		}},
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
		{"query whitespace only", "q=+++", false, func(t *testing.T, p ListParams) {
			if p.Query != "" {
				t.Errorf("Query = %q, want empty", p.Query)
			}
		}},
		{"query at max length", "q=" + strings.Repeat("x", maxQueryRunes), false, nil},
		{"query too long", "q=" + strings.Repeat("x", maxQueryRunes+1), true, nil},
		{"query counts runes not bytes", "q=" + strings.Repeat("é", maxQueryRunes), false, nil},
		{"query one rune too long (multibyte)", "q=" + strings.Repeat("é", maxQueryRunes+1), true, nil},
		{"all params together", "done=true&limit=5&offset=2&order=desc&q=milk", false, func(t *testing.T, p ListParams) {
			if p.Done == nil || !*p.Done {
				t.Errorf("Done = %v, want true", p.Done)
			}
			if p.Limit != 5 || p.Offset != 2 || !p.Desc || p.Query != "milk" {
				t.Errorf("unexpected params: %+v", p)
			}
		}},
		{"one bad param fails the lot", "limit=5&order=sideways", true, nil},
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

func FuzzParseListParams(f *testing.F) {
	for _, seed := range []string{
		"", "done=true", "limit=0", "limit=10&offset=5", "order=desc", "q=milk",
		"limit=" + strings.Repeat("9", 20), "offset=-1", "q=%FF%FE",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		q, err := url.ParseQuery(raw)
		if err != nil {
			t.Skip()
		}
		p, err := parseListParams(q)
		if err != nil {
			return
		}
		if p.Limit < 1 {
			t.Errorf("Limit = %d, want >= 1", p.Limit)
		}
		if p.Offset < 0 {
			t.Errorf("Offset = %d, want >= 0", p.Offset)
		}
		if p.Query != strings.TrimSpace(p.Query) {
			t.Errorf("Query %q not trimmed", p.Query)
		}
	})
}

func BenchmarkParseListParams(b *testing.B) {
	q := url.Values{
		"done":   {"true"},
		"limit":  {"25"},
		"offset": {"50"},
		"order":  {"desc"},
		"q":      {"milk"},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := parseListParams(q); err != nil {
			b.Fatal(err)
		}
	}
}

func TestParseID(t *testing.T) {
	tests := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{"1", 1, false},
		{"42", 42, false},
		{"9223372036854775807", 9223372036854775807, false},
		{"0", 0, true},
		{"-5", 0, true},
		{"-9223372036854775808", 0, true},
		{"", 0, true},
		{" 1", 0, true},
		{"1 ", 0, true},
		{"abc", 0, true},
		{"1.5", 0, true},
		{"0x10", 0, true},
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

func FuzzParseID(f *testing.F) {
	for _, seed := range []string{"1", "0", "-1", "abc", "", "9223372036854775807", "9223372036854775808"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		r := httptest.NewRequest(http.MethodGet, "/tasks/x", nil)
		r.SetPathValue("id", raw)
		id, err := parseID(r)
		if err == nil && id <= 0 {
			t.Errorf("parseID(%q) = %d with nil error, want id > 0", raw, id)
		}
	})
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Title string `json:"title"`
	}
	tests := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int    // 0 means success
		wantTitle   string // checked on success
	}{
		// success
		{"ok", "application/json", `{"title":"x"}`, 0, "x"},
		{"ok with charset", "application/json; charset=utf-8", `{"title":"x"}`, 0, "x"},
		{"ok with trailing newline", "application/json", "{\"title\":\"x\"}\n", 0, "x"},
		{"ok with surrounding whitespace", "application/json", "  {\"title\":\"x\"}  ", 0, "x"},
		{"ok unicode", "application/json", `{"title":"é"}`, 0, "é"},
		{"duplicate keys last wins", "application/json", `{"title":"a","title":"x"}`, 0, "x"},

		// content type
		{"missing content type", "", `{"title":"x"}`, http.StatusUnsupportedMediaType, ""},
		{"wrong content type", "text/plain", `{"title":"x"}`, http.StatusUnsupportedMediaType, ""},
		{"form content type", "application/x-www-form-urlencoded", `title=x`, http.StatusUnsupportedMediaType, ""},

		// malformed bodies
		{"empty body", "application/json", ``, http.StatusBadRequest, ""},
		{"whitespace only body", "application/json", `   `, http.StatusBadRequest, ""},
		{"truncated", "application/json", `{"title":`, http.StatusBadRequest, ""},
		{"unknown field", "application/json", `{"nope":1}`, http.StatusBadRequest, ""},
		{"wrong field type", "application/json", `{"title":5}`, http.StatusBadRequest, ""},
		{"array body", "application/json", `[]`, http.StatusBadRequest, ""},
		{"number body", "application/json", `5`, http.StatusBadRequest, ""},
		{"string body", "application/json", `"x"`, http.StatusBadRequest, ""},
		{"trailing value", "application/json", `{"title":"x"} {}`, http.StatusBadRequest, ""},
		{"trailing garbage", "application/json", `{"title":"x"} garbage`, http.StatusBadRequest, ""},

		// size limit
		{"too large", "application/json", `{"title":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, ""},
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
				if dst.Title != tc.wantTitle {
					t.Errorf("Title = %q, want %q", dst.Title, tc.wantTitle)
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
		name         string
		method       string
		path         string
		wantStatus   int
		wantAllow    bool
		wantAllowHas string
	}{
		{"matched route", http.MethodGet, "/tasks", http.StatusOK, false, ""},
		{"head matches get route", http.MethodHead, "/tasks", http.StatusOK, false, ""},
		{"unknown path", http.MethodGet, "/nope", http.StatusNotFound, false, ""},
		{"trailing slash is a different path", http.MethodGet, "/tasks/", http.StatusNotFound, false, ""},
		{"wrong method post", http.MethodPost, "/tasks", http.StatusMethodNotAllowed, true, http.MethodGet},
		{"wrong method delete", http.MethodDelete, "/tasks", http.StatusMethodNotAllowed, true, http.MethodGet},
		{"wrong method options", http.MethodOptions, "/tasks", http.StatusMethodNotAllowed, true, http.MethodGet},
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
			if tc.wantAllowHas != "" && !strings.Contains(w.Header().Get("Allow"), tc.wantAllowHas) {
				t.Errorf("Allow = %q, want it to contain %q", w.Header().Get("Allow"), tc.wantAllowHas)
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
			name:         "last page has only prev",
			url:          "/tasks",
			params:       ListParams{Limit: 10, Offset: 10},
			total:        20,
			wantContains: []string{`rel="prev"`, "offset=0"},
			wantAbsent:   []string{`rel="next"`},
		},
		{
			name:         "one item spills onto next page",
			url:          "/tasks",
			params:       ListParams{Limit: 10, Offset: 0},
			total:        11,
			wantContains: []string{`rel="next"`, "offset=10"},
			wantAbsent:   []string{`rel="prev"`},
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
			name:         "other filters are preserved",
			url:          "/tasks?q=milk&order=desc",
			params:       ListParams{Limit: 10, Offset: 0},
			total:        25,
			wantContains: []string{`rel="next"`, "q=milk", "order=desc"},
		},
		{
			name:         "existing offset is replaced not duplicated",
			url:          "/tasks?offset=0",
			params:       ListParams{Limit: 10, Offset: 0},
			total:        25,
			wantContains: []string{`rel="next"`, "offset=10"},
			wantAbsent:   []string{"offset=0"},
		},
		{
			name:       "single page has no links",
			url:        "/tasks",
			params:     ListParams{Limit: 10, Offset: 0},
			total:      3,
			wantAbsent: []string{"rel="},
		},
		{
			name:       "exactly one full page has no links",
			url:        "/tasks",
			params:     ListParams{Limit: 10, Offset: 0},
			total:      10,
			wantAbsent: []string{"rel="},
		},
		{
			name:       "empty result has no links",
			url:        "/tasks",
			params:     ListParams{Limit: 10, Offset: 0},
			total:      0,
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
