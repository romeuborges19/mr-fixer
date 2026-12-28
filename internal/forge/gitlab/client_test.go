package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
)

func TestFindOpenMRRespectsOnlyAuthored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			t.Fatalf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"currentUser": map[string]any{"username": "dev"},
				"project": map[string]any{
					"mergeRequests": map[string]any{
						"nodes": []map[string]any{
							{
								"iid":          "77",
								"title":        "Teammate MR",
								"webUrl":       "https://gitlab.test/org/app/-/merge_requests/77",
								"state":        "opened",
								"sourceBranch": "feat-x",
								"targetBranch": "main",
								"diffHeadSha":  "111",
								"author":       map[string]any{"username": "otherdev"},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	t.Setenv("TEST_GL_TOKEN", "secret-tok")
	p := New(config.GitLabConfig{
		Hosts: []config.GitLabHostConfig{{Host: "gitlab.test", TokenEnv: "TEST_GL_TOKEN"}},
	})
	p.endpointFmt = func(string) string { return srv.URL }

	remote := domain.RepoRemote{Host: "gitlab.test", ProjectPath: "org/app"}
	mr, err := p.FindOpenMR(context.Background(), remote, "feat-x", true)
	if err != nil {
		t.Fatalf("FindOpenMR(onlyAuthored=true): %v", err)
	}
	if mr != nil {
		t.Fatalf("expected nil for teammate MR when onlyAuthored=true, got %+v", mr)
	}

	mr, err = p.FindOpenMR(context.Background(), remote, "feat-x", false)
	if err != nil {
		t.Fatalf("FindOpenMR(onlyAuthored=false): %v", err)
	}
	if mr == nil || mr.Key.MRIID != 77 {
		t.Fatalf("expected MR 77, got %+v", mr)
	}
}

func TestFetchReviewSnapshotParsesDiscussionsAndReviewerStates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !strings.Contains(req["query"].(string), "discussions") {
			t.Fatalf("unexpected query: %v", req["query"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"currentUser": map[string]any{"username": "dev"},
				"project": map[string]any{
					"mergeRequest": map[string]any{
						"iid":          "42",
						"title":        "Fix auth",
						"webUrl":       "https://gitlab.test/org/app/-/merge_requests/42",
						"state":        "opened",
						"sourceBranch": "fix-auth",
						"targetBranch": "main",
						"diffHeadSha":  "deadbeef",
						"author":       map[string]any{"username": "dev"},
						"reviewers": map[string]any{
							"nodes": []map[string]any{
								{
									"username": "alice",
									"mergeRequestInteraction": map[string]any{
										"reviewState": "REQUESTED_CHANGES",
									},
								},
							},
						},
						"discussions": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []map[string]any{
								{
									"id":         "disc-1",
									"resolved":   false,
									"resolvable": true,
									"notes": map[string]any{
										"nodes": []map[string]any{
											{
												"id":        "note-1",
												"system":    false,
												"createdAt": "2026-12-28T13:00:00Z",
												"updatedAt": "2026-12-28T13:00:00Z",
												"body":      "Handle nil token here",
												"author":    map[string]any{"username": "alice"},
												"position": map[string]any{
													"newPath":      "auth.go",
													"oldPath":      "auth.go",
													"newLine":      42,
													"oldLine":      0,
													"positionType": "text",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	t.Setenv("TEST_GL_TOKEN", "secret-tok")
	p := New(config.GitLabConfig{
		Hosts: []config.GitLabHostConfig{{Host: "gitlab.test", TokenEnv: "TEST_GL_TOKEN"}},
	})
	p.endpointFmt = func(string) string { return srv.URL }

	mr := domain.MergeRequest{
		Key: domain.FixerKey{Forge: "gitlab", Host: "gitlab.test", ProjectPath: "org/app", MRIID: 42},
	}
	snap, err := p.FetchReviewSnapshot(context.Background(), mr)
	if err != nil {
		t.Fatalf("FetchReviewSnapshot: %v", err)
	}
	if snap.ReviewerStates["alice"] != "REQUESTED_CHANGES" {
		t.Fatalf("unexpected reviewer states: %+v", snap.ReviewerStates)
	}
	if len(snap.Discussions) != 1 || len(snap.Discussions[0].Notes) != 1 {
		t.Fatalf("unexpected discussions: %+v", snap.Discussions)
	}
	pos := snap.Discussions[0].Notes[0].Position
	if pos == nil || pos.NewPath != "auth.go" || pos.NewLine != 42 {
		t.Fatalf("unexpected diff position: %+v", pos)
	}
}
