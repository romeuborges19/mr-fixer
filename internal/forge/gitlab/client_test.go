package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

var (
	_ ports.ForgeProvider = (*Provider)(nil)
	_ ports.Diagnoser     = (*Provider)(nil)
)

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type obj = map[string]any

func newTestProvider(t *testing.T, logger *slog.Logger, handler http.HandlerFunc) *Provider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("TEST_GL_TOKEN", "secret-tok")
	p := New(config.GitLabConfig{
		Hosts: []config.GitLabHostConfig{{Host: "gitlab.test", TokenEnv: "TEST_GL_TOKEN"}},
	}, logger)
	p.endpointFmt = func(string) string { return srv.URL }
	return p
}

func respond(t *testing.T, w http.ResponseWriter, data obj) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(obj{"data": data}); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func decodeRequest(t *testing.T, r *http.Request) gqlRequest {
	t.Helper()
	var req gqlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("decode request: %v", err)
	}
	return req
}

func mrNode(iid, author, sourcePath string) obj {
	return obj{
		"iid":           iid,
		"state":         "OPENED",
		"sourceBranch":  "feat-x",
		"targetBranch":  "main",
		"author":        obj{"username": author},
		"sourceProject": obj{"fullPath": sourcePath},
	}
}

func noteNode(id, discussion, level string, resolved bool) obj {
	return obj{
		"id":                     id,
		"createdAt":              "2026-12-28T13:00:00Z",
		"updatedAt":              "2026-12-28T13:00:00Z",
		"author":                 obj{"username": "alice"},
		"maxAccessLevelOfAuthor": level,
		"discussion":             obj{"id": discussion, "resolved": resolved},
	}
}

func snapshotData(next string, notes ...obj) obj {
	node := mrNode("42", "dev", "org/app")
	states := []string{"REQUESTED_CHANGES", "REVIEW_STARTED", "REVIEW_FAILED"}
	reviewers := []obj{}
	for i, state := range states {
		reviewers = append(reviewers, obj{
			"username":                fmt.Sprintf("r%d", i),
			"mergeRequestInteraction": obj{"reviewState": state},
		})
	}
	node["reviewers"] = obj{"nodes": reviewers}
	node["notes"] = obj{
		"pageInfo": obj{"hasNextPage": next != "", "endCursor": next},
		"nodes":    notes,
	}
	return obj{"currentUser": obj{"username": "dev"}, "project": obj{"mergeRequest": node}}
}

func testMR() domain.MergeRequest {
	return domain.MergeRequest{Key: domain.FixerKey{Forge: "gitlab", Host: "gitlab.test", ProjectPath: "org/app", MRIID: 42}}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		unavailable bool
		notFound    bool
	}{
		{"unauthorized", 401, "no", true, false},
		{"forbidden", 403, "no", true, false},
		{"rate limited", 429, "no", true, false},
		{"server error", 502, "no", true, false},
		{"bad request", 400, "no", false, false},
		{"graphql errors", 200, `{"errors":[{"message":"boom"}]}`, false, false},
		{"null project", 200, `{"data":{"currentUser":{"username":"dev"},"project":null}}`, false, true},
		{"null merge request", 200, `{"data":{"currentUser":{"username":"dev"},"project":{"mergeRequest":null}}}`, false, true},
		{"anonymous", 200, `{"data":{"currentUser":null,"project":null}}`, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProvider(t, nil, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := p.FetchReviewSnapshot(context.Background(), testMR())
			if err == nil {
				t.Fatal("expected error")
			}
			if got := errors.Is(err, ports.ErrForgeUnavailable); got != tc.unavailable {
				t.Errorf("unavailable = %v, err %v", got, err)
			}
			if got := errors.Is(err, ports.ErrMRNotFound); got != tc.notFound {
				t.Errorf("not found = %v, err %v", got, err)
			}
		})
	}
}

func TestTransportAndTokenFailuresAreUnavailable(t *testing.T) {
	p := newTestProvider(t, nil, func(http.ResponseWriter, *http.Request) {})
	p.endpointFmt = func(string) string { return "http://127.0.0.1:1" }
	if _, err := p.CurrentUser(context.Background(), "gitlab.test"); !errors.Is(err, ports.ErrForgeUnavailable) {
		t.Fatalf("transport: %v", err)
	}

	p = New(config.GitLabConfig{
		Hosts:          []config.GitLabHostConfig{{Host: "gitlab.test", TokenCommand: "sleep 5; echo tok"}},
		RequestTimeout: 50 * time.Millisecond,
	}, nil)
	start := time.Now()
	if _, err := p.CurrentUser(context.Background(), "gitlab.test"); !errors.Is(err, ports.ErrForgeUnavailable) {
		t.Fatalf("token command: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("token command not bounded: %v", elapsed)
	}
}

func TestFetchReviewSnapshotPaginatesAndGroupsNotes(t *testing.T) {
	p := newTestProvider(t, nil, func(w http.ResponseWriter, r *http.Request) {
		req := decodeRequest(t, r)
		if !strings.Contains(req.Query, "filter: ONLY_COMMENTS") {
			t.Errorf("unexpected query: %s", req.Query)
		}
		switch req.Variables["after"] {
		case nil:
			first := noteNode("gid://gitlab/DiffNote/1", "d1", "Developer", true)
			first["position"] = obj{"newPath": "auth.go", "newLine": 42}
			respond(t, w, snapshotData("c1", first, noteNode("gid://gitlab/Note/2", "d2", "Minimal Access", false)))
		case "c1":
			respond(t, w, snapshotData("", noteNode("gid://gitlab/DiffNote/3", "d1", "Maintainer", true)))
		default:
			t.Errorf("unexpected cursor: %v", req.Variables["after"])
		}
	})

	snap, err := p.FetchReviewSnapshot(context.Background(), testMR())
	if err != nil {
		t.Fatalf("FetchReviewSnapshot: %v", err)
	}
	if snap.MR.State != domain.MRStateOpened || snap.CurrentUser != "dev" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.ReviewerStates["r0"] != domain.ReviewStateRequestedChanges ||
		snap.ReviewerStates["r1"] != domain.ReviewStateReviewStarted ||
		snap.ReviewerStates["r2"] != "review_failed" {
		t.Fatalf("unexpected reviewer states: %+v", snap.ReviewerStates)
	}
	if len(snap.Discussions) != 2 || snap.Discussions[0].ID != "d1" || snap.Discussions[1].ID != "d2" {
		t.Fatalf("unexpected discussions: %+v", snap.Discussions)
	}
	notes := snap.Discussions[0].Notes
	if !snap.Discussions[0].Resolved || len(notes) != 2 || notes[0].ID != "gid://gitlab/DiffNote/1" || notes[1].ID != "gid://gitlab/DiffNote/3" {
		t.Fatalf("unexpected grouping: %+v", snap.Discussions[0])
	}
	if notes[0].AuthorAccessLevel != domain.AccessLevelDeveloper || notes[1].AuthorAccessLevel != domain.AccessLevelMaintainer ||
		snap.Discussions[1].Notes[0].AuthorAccessLevel != domain.AccessLevelNone {
		t.Fatalf("unexpected access levels: %+v", snap.Discussions)
	}
	if pos := notes[0].Position; pos == nil || pos.NewPath != "auth.go" || pos.NewLine != 42 {
		t.Fatalf("unexpected position: %+v", pos)
	}
}

func TestFetchReviewSnapshotWarnsAtPageCap(t *testing.T) {
	var logs bytes.Buffer
	pages := 0
	p := newTestProvider(t, slog.New(slog.NewTextHandler(&logs, nil)), func(w http.ResponseWriter, _ *http.Request) {
		pages++
		respond(t, w, snapshotData("more"))
	})
	if _, err := p.FetchReviewSnapshot(context.Background(), testMR()); err != nil {
		t.Fatalf("FetchReviewSnapshot: %v", err)
	}
	if pages != maxNotePages || !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), testMR().Key.String()) {
		t.Fatalf("pages = %d, logs = %q", pages, logs.String())
	}
}

func TestFindOpenMR(t *testing.T) {
	projects := map[string][]obj{}
	p := newTestProvider(t, nil, func(w http.ResponseWriter, r *http.Request) {
		path, _ := decodeRequest(t, r).Variables["projectPath"].(string)
		respond(t, w, obj{
			"currentUser": obj{"username": "dev"},
			"project":     obj{"mergeRequests": obj{"nodes": projects[path]}},
		})
	})
	upstream := domain.RepoRemote{Host: "gitlab.test", ProjectPath: "org/app"}
	wt := domain.GitWorktree{
		Branch:   "feat-x",
		Remote:   domain.RepoRemote{Host: "gitlab.test", ProjectPath: "Dev/app"},
		Upstream: &upstream,
	}
	cases := []struct {
		name         string
		upstream     []obj
		fork         []obj
		onlyAuthored bool
		want         string
	}{
		{"upstream from own fork", []obj{mrNode("1", "dev", "other/app"), mrNode("2", "dev", "dev/app")}, []obj{mrNode("3", "dev", "dev/app")}, true, "gitlab:gitlab.test/org/app#2"},
		{"falls back to remote", []obj{mrNode("1", "dev", "other/app")}, []obj{mrNode("3", "dev", "dev/app")}, true, "gitlab:gitlab.test/Dev/app#3"},
		{"teammate filtered", []obj{mrNode("2", "mate", "dev/app")}, nil, true, ""},
		{"teammate allowed", []obj{mrNode("2", "mate", "dev/app")}, nil, false, "gitlab:gitlab.test/org/app#2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projects["org/app"], projects["Dev/app"] = tc.upstream, tc.fork
			mr, err := p.FindOpenMR(context.Background(), wt, tc.onlyAuthored)
			if err != nil {
				t.Fatalf("FindOpenMR: %v", err)
			}
			got := ""
			if mr != nil {
				got = mr.Key.String()
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDiagnose(t *testing.T) {
	p := newTestProvider(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		respond(t, w, obj{"currentUser": obj{"username": "dev"}})
	})
	got := p.Diagnose(context.Background())
	want := ports.Diagnostic{Name: "gitlab gitlab.test", Detail: "authenticated as @dev"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("unexpected diagnostics: %+v", got)
	}
}
