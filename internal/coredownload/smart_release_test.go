package coredownload

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestSmartLatestSelectsPublishedReleaseAcrossPages(t *testing.T) {
	for _, tt := range []struct {
		name  string
		pages []string
		want  string
	}{
		{
			name: "unordered including Alpha and drafts",
			pages: []string{`[
				{"id":10,"tag_name":"old-first","published_at":"2026-12-04T07:36:18Z","created_at":"2026-12-05T00:00:00Z"},
				{"id":50,"tag_name":"unpublished","draft":true,"published_at":null},
				{"id":20,"tag_name":"newest-alpha","prerelease":true,"published_at":"2026-12-04T23:51:35Z","created_at":"2026-12-01T00:00:00Z"},
				{"id":30,"tag_name":"older-stable","published_at":"2026-12-03T12:00:00Z"}
			]`},
			want: "newest-alpha",
		},
		{
			name: "newest on linked second page",
			pages: []string{
				`[{"id":10,"tag_name":"old-first","published_at":"2026-12-04T07:36:18Z"}]`,
				`[{"id":20,"tag_name":"newest-alpha","prerelease":true,"published_at":"2026-12-04T23:51:35Z"}]`,
			},
			want: "newest-alpha",
		},
		{
			name: "equal publication times use release ID",
			pages: []string{`[
				{"id":10,"tag_name":"older-stable","published_at":"2026-12-04T23:51:35Z"},
				{"id":20,"tag_name":"newest-alpha","prerelease":true,"published_at":"2026-12-04T23:51:35Z"}
			]`},
			want: "newest-alpha",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var pagesRead int
			var tagsRead []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/"+smartRepository+"/releases" {
					page := 1
					if value := r.URL.Query().Get("page"); value != "" {
						var err error
						page, err = strconv.Atoi(value)
						if err != nil || page < 1 || page > len(tt.pages) {
							t.Errorf("unexpected release page %q", value)
							http.Error(w, "unexpected page", http.StatusBadRequest)
							return
						}
					}
					pagesRead++
					if page < len(tt.pages) {
						w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/repos/%s/releases?page=%d>; rel="next"`, smartRepository, page+1))
					}
					fmt.Fprint(w, tt.pages[page-1])
					return
				}
				tag := strings.TrimPrefix(r.URL.Path, "/repos/"+smartRepository+"/releases/tags/")
				tagsRead = append(tagsRead, tag)
				json.NewEncoder(w).Encode(release{TagName: tag, Prerelease: true})
			}))
			defer server.Close()
			t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
			t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", server.URL)

			got, err := fetchSmartRelease(context.Background(), "latest")
			if err != nil {
				t.Fatal(err)
			}
			if got.TagName != tt.want || !got.Prerelease {
				t.Fatalf("latest = %+v, want %s Alpha", got, tt.want)
			}
			if pagesRead != len(tt.pages) || len(tagsRead) != 1 || tagsRead[0] != tt.want {
				t.Fatalf("pages read = %d, tags fetched = %v", pagesRead, tagsRead)
			}
		})
	}
}

func TestSmartLatestIncompleteDiscoveryDoesNotSelectOlderRelease(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pages   []string
		wantErr string
	}{
		{"empty list", []string{`[]`}, "no published Smart release"},
		{"only drafts", []string{`[{"tag_name":"draft","draft":true,"published_at":null}]`}, "no published Smart release"},
		{"missing publication time", []string{`[
			{"tag_name":"older","published_at":"2026-12-04T07:36:18Z"},
			{"tag_name":"unknown-time","published_at":null}
		]`}, "published_at"},
		{"invalid publication time", []string{`[{"tag_name":"invalid-time","published_at":"invalid"}]`}, "published_at"},
		{"missing tag", []string{`[{"published_at":"2026-12-04T23:51:35Z"}]`}, "tag_name"},
		{"invalid later page", []string{
			`[{"tag_name":"older","published_at":"2026-12-04T07:36:18Z"}]`,
			`[{"tag_name":`,
		}, "release list page 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var tagRequests int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/tags/") {
					tagRequests++
					json.NewEncoder(w).Encode(release{TagName: "older"})
					return
				}
				page := 1
				if value := r.URL.Query().Get("page"); value != "" {
					page, _ = strconv.Atoi(value)
				}
				if page < len(tt.pages) {
					w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com/repos/%s/releases?page=%d>; rel="next"`, smartRepository, page+1))
				}
				fmt.Fprint(w, tt.pages[page-1])
			}))
			defer server.Close()
			t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
			t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", server.URL)

			_, err := fetchSmartRelease(context.Background(), "latest")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
			if tagRequests != 0 {
				t.Fatalf("incomplete discovery fetched %d release tags", tagRequests)
			}
		})
	}
}
