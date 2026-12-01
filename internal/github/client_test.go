/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package github

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// githubStub is a minimal in-memory GitHub REST API: one repo with a main
// branch. It enforces the two rules the client has to respect -- a PR needs
// a head with commits beyond its base, and a second PR for the same head is
// refused -- and records every request.
type githubStub struct {
	t        *testing.T
	branches map[string]string            // branch -> head sha
	files    map[string]map[string]string // branch -> path -> content
	prs      map[string]string            // head branch -> html_url
	requests []string                     // "METHOD /path?query"
}

func newGithubStub(t *testing.T) (*githubStub, *RESTClient) {
	t.Helper()
	stub := &githubStub{
		t:        t,
		branches: map[string]string{"main": "sha-main"},
		files:    map[string]map[string]string{},
		prs:      map[string]string{},
	}
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)

	client := NewRESTClient("test-token")
	client.BaseURL = server.URL
	return stub, client
}

func (s *githubStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests = append(s.requests, r.Method+" "+r.URL.RequestURI())
	if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
		s.t.Errorf("Authorization = %q", got)
	}

	const repoPrefix = "/repos/" + testRepo
	path := strings.TrimPrefix(r.URL.Path, repoPrefix)
	body, _ := io.ReadAll(r.Body)
	var payload map[string]string
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			s.t.Errorf("request body is not JSON: %v", err)
		}
	}

	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}

	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		sha, ok := s.branches[strings.TrimPrefix(path, "/git/ref/heads/")]
		if !ok {
			reply(http.StatusNotFound, notFound)
			return
		}
		reply(http.StatusOK, map[string]any{"object": map[string]string{"sha": sha}})

	case r.Method == http.MethodPost && path == "/git/refs":
		branch := strings.TrimPrefix(payload["ref"], "refs/heads/")
		if _, exists := s.branches[branch]; exists {
			reply(http.StatusUnprocessableEntity, apiMessage("Reference already exists"))
			return
		}
		s.branches[branch] = payload["sha"]
		reply(http.StatusCreated, map[string]string{})

	case strings.HasPrefix(path, "/contents/"):
		file := strings.TrimPrefix(path, "/contents/")
		if r.Method == http.MethodGet {
			if _, ok := s.files[r.URL.Query().Get("ref")][file]; !ok {
				reply(http.StatusNotFound, notFound)
				return
			}
			reply(http.StatusOK, map[string]string{"path": file})
			return
		}
		branch := payload["branch"]
		if _, exists := s.files[branch][file]; exists {
			reply(http.StatusUnprocessableEntity, apiMessage(`"sha" wasn't supplied.`))
			return
		}
		content, err := base64.StdEncoding.DecodeString(payload["content"])
		if err != nil {
			s.t.Errorf("content is not base64: %v", err)
		}
		if s.files[branch] == nil {
			s.files[branch] = map[string]string{}
		}
		s.files[branch][file] = string(content)
		s.branches[branch] = "sha-" + file // the commit moves the branch head
		reply(http.StatusCreated, map[string]string{})

	case r.Method == http.MethodPost && path == "/pulls":
		head, base := payload["head"], payload["base"]
		switch {
		case s.branches[head] == s.branches[base]:
			reply(http.StatusUnprocessableEntity, apiMessage("No commits between "+base+" and "+head))
		case s.prs[head] != "":
			reply(http.StatusUnprocessableEntity, apiMessage("A pull request already exists for "+head))
		default:
			s.prs[head] = "https://github.com/" + testRepo + "/pull/1"
			reply(http.StatusCreated, map[string]string{"html_url": s.prs[head]})
		}

	case r.Method == http.MethodGet && path == "/pulls":
		_, branch, _ := strings.Cut(r.URL.Query().Get("head"), ":")
		prs := []map[string]string{}
		if url := s.prs[branch]; url != "" {
			prs = append(prs, map[string]string{"html_url": url})
		}
		reply(http.StatusOK, prs)

	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
		reply(http.StatusNotFound, notFound)
	}
}

// apiMessage is the body GitHub sends with an error status.
func apiMessage(msg string) map[string]string {
	return map[string]string{"message": msg}
}

var notFound = apiMessage("Not Found")

// A branch cut from main with nothing committed cannot become a PR; this is
// the rule the report commit exists to satisfy.
func TestRESTClientPRWithoutCommitIsRejected(t *testing.T) {
	_, client := newGithubStub(t)

	if err := client.CreateBranch(t.Context(), testRepo, "main", "hivemind/incident-x"); err != nil {
		t.Fatalf("CreateBranch() error: %v", err)
	}
	_, err := client.CreatePR(t.Context(), testRepo, "title", "body", "hivemind/incident-x", "main")
	if err == nil || !strings.Contains(err.Error(), "No commits between") {
		t.Fatalf("CreatePR() err = %v, want the no-commits rejection", err)
	}
}

func TestRESTClientOpenIncidentPREndToEnd(t *testing.T) {
	stub, client := newGithubStub(t)
	triage := incidentFixture(fullOutputs())

	url, err := OpenIncidentPR(t.Context(), client, testRepo, triage)
	if err != nil {
		t.Fatalf("OpenIncidentPR() error: %v", err)
	}
	if url != "https://github.com/"+testRepo+"/pull/1" {
		t.Errorf("url = %q", url)
	}

	const branch = "hivemind/incident-podcrashlooping-ab12cd34-1783936800"
	const file = "incidents/podcrashlooping-ab12cd34-1783936800.md"
	content, ok := stub.files[branch][file]
	if !ok {
		t.Fatalf("report not committed at %s on %s; files: %v", file, branch, stub.files)
	}
	if !strings.Contains(content, `"rootCause": "memory leak"`) {
		t.Errorf("committed report missing findings:\n%s", content)
	}
}

// A reconcile that crashed after opening the PR runs the whole sequence
// again: every step must settle on what is already there.
func TestRESTClientOpenIncidentPRIsIdempotent(t *testing.T) {
	stub, client := newGithubStub(t)
	triage := incidentFixture(fullOutputs())

	first, err := OpenIncidentPR(t.Context(), client, testRepo, triage)
	if err != nil {
		t.Fatalf("first OpenIncidentPR() error: %v", err)
	}
	second, err := OpenIncidentPR(t.Context(), client, testRepo, triage)
	if err != nil {
		t.Fatalf("second OpenIncidentPR() error: %v", err)
	}
	if second != first {
		t.Errorf("second run returned %q, want the existing PR %q", second, first)
	}
	if len(stub.prs) != 1 {
		t.Errorf("got %d PRs, want 1", len(stub.prs))
	}
	puts := 0
	for _, req := range stub.requests {
		if strings.HasPrefix(req, http.MethodPut+" ") {
			puts++
		}
	}
	if puts != 1 {
		t.Errorf("report was written %d times, want 1", puts)
	}
}

func TestRESTClientCommitFileReportsWriteFailure(t *testing.T) {
	// The existence check answering 404 is the normal case and not an
	// error; a failing write is, and must carry GitHub's status.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
	}))
	t.Cleanup(server.Close)
	client := NewRESTClient("test-token")
	client.BaseURL = server.URL

	err := client.CommitFile(t.Context(), testRepo, "hivemind/incident-x", "incidents/a.md", "msg", []byte("report"))
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "incidents/a.md") {
		t.Fatalf("CommitFile() err = %v, want a 403 naming the path", err)
	}
}
