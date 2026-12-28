// Copyright 2026 Palantir Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/go-baseapp/baseapp"
	"github.com/palantir/go-githubapp/appconfig"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/palantir/policy-bot/policy"
	"github.com/palantir/policy-bot/policy/common"
	"github.com/palantir/policy-bot/policy/simulated"
	"github.com/palantir/policy-bot/pull"
	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only the bottom PR changes config. The owner has approved that PR.
func TestStackEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name, action, stack, target, state               string
		simulatedBase                                    string
		bottom, disabled, approved, omitStack, truncated bool
	}{
		{name: "bottom", action: "opened", stack: "develop", target: "develop", state: "success", bottom: true},
		{name: "upper", action: "opened", stack: "develop", target: "develop", state: "pending"},
		{name: "push", action: "synchronize", stack: "develop", target: "develop", state: "pending", omitStack: true},
		{name: "truncated", action: "opened", stack: "develop", target: "develop", state: "error", approved: true, truncated: true},
		{name: "approval", action: "submitted", stack: "develop", target: "develop", state: "success", approved: true, omitStack: true},
		{name: "dismissal", action: "dismissed", stack: "develop", target: "develop", state: "pending", omitStack: true},
		{name: "retarget", action: "edited", stack: "release/1", target: "release/1", state: "success", approved: true},
		{name: "removed", action: "edited", target: "feature", state: "success", omitStack: true},
		{name: "disabled", action: "opened", stack: "develop", target: "feature", state: "success", disabled: true},
		{name: "simulation", action: "simulate", stack: "develop", target: "develop"},
		{name: "simulate release", action: "simulate", stack: "develop", target: "release/1", simulatedBase: "release/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			number, base, branch, head := 2, "feature", "tests", "bbb"
			if tc.bottom {
				number, base, branch, head = 1, "develop", "feature", "aaa"
			}
			repo := &github.Repository{
				ID: new(int64(1)), Name: new("repo"), Owner: &github.User{Login: new("org")},
				DefaultBranch: new("develop"),
			}
			pr := &github.PullRequest{
				Number: &number, State: new("open"), Title: new("change"), Draft: new(false),
				ChangedFiles: new(1),
				User:         &github.User{Login: new("author")},
				CreatedAt:    &github.Timestamp{Time: time.Unix(1, 0)},
				Base:         &github.PullRequestBranch{Ref: &base, Repo: repo},
				Head:         &github.PullRequestBranch{Ref: &branch, SHA: &head, Repo: repo},
			}
			if tc.stack != "" {
				pr.Stack = &github.PullRequestStack{Base: &github.PullRequestStackBase{Ref: tc.stack}}
			}
			api := &stackAPI{t: t, pr: pr, target: tc.target, approved: tc.approved, truncated: tc.truncated}
			b := Base{
				ClientCreator: api,
				BaseConfig:    &baseapp.HTTPConfig{},
				PullOpts:      &PullEvaluationOptions{UseStackBase: !tc.disabled, StatusCheckContext: DefaultStatusCheckContext},
				ConfigFetcher: &ConfigFetcher{
					Options:         &policy.GlobalOptions{},
					Loader:          appconfig.NewLoader([]string{"policy.yml"}),
					SeenPolicyCache: NewSeenPolicyCache(),
				},
			}
			if tc.action == "simulate" {
				loc := pull.Locator{Owner: "org", Repo: "repo", Number: number, Value: pr}
				options := simulated.Options{BaseBranch: tc.simulatedBase}
				result, err := (&Simulate{b}).getSimulatedResult(t.Context(), githubapp.Installation{}, loc, options)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NoError(t, result.Error)
				assert.Equal(t, common.StatusPending, result.Status)
				assert.Empty(t, api.statuses)
				return
			}

			eventPR := *pr
			if tc.omitStack {
				eventPR.Stack = nil
			}
			event := map[string]any{"action": tc.action, "repository": repo, "pull_request": eventPR}
			review := tc.action == "submitted" || tc.action == "dismissed"
			if review {
				state := "approved"
				if tc.action == "dismissed" {
					state = "dismissed"
				}
				event["review"] = map[string]string{"state": state}
			}
			payload, err := json.Marshal(event)
			require.NoError(t, err)
			if review {
				err = (&PullRequestReview{b}).Handle(t.Context(), "pull_request_review", "", payload)
			} else {
				err = (&PullRequest{b}).Handle(t.Context(), "pull_request", "", payload)
			}
			if tc.truncated {
				require.ErrorContains(t, err, "300-file limit")
			} else {
				require.NoError(t, err)
			}
			require.Len(t, api.statuses, 1)
			assert.Equal(t, "policy-bot: "+tc.target, api.statuses[0].GetContext())
			assert.Equal(t, tc.state, api.statuses[0].GetState())
			assert.Equal(t, tc.omitStack, api.loadedPR)
		})
	}
}

type stackAPI struct {
	githubapp.ClientCreator
	t                             *testing.T
	pr                            *github.PullRequest
	target                        string
	approved, loadedPR, truncated bool
	statuses                      []github.RepoStatus
}

func (a *stackAPI) NewInstallationClient(int64) (*github.Client, error) {
	return github.NewClient(github.WithHTTPClient(&http.Client{Transport: a}))
}

func (a *stackAPI) NewInstallationV4Client(int64) (*githubv4.Client, error) {
	return githubv4.NewClient(&http.Client{Transport: a}), nil
}

func (a *stackAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	const repo = "/repos/org/repo"
	prPath := fmt.Sprintf("%s/pulls/%d", repo, a.pr.GetNumber())
	head := a.pr.GetHead().GetSHA()
	var body string
	switch r.Method + " " + r.URL.Path {
	case "GET " + prPath:
		a.loadedPR = true
		data, err := json.Marshal(a.pr)
		require.NoError(a.t, err)
		body = string(data)
	case "GET " + repo + "/contents/policy.yml":
		assert.Equal(a.t, a.target, r.URL.Query().Get("ref"))
		config := fmt.Sprintf(`policy:
  approval: [owner]
approval_rules:
  - name: owner
    if:
      targets_branch: {pattern: "^%s$"}
      changed_files: {paths: ["^config/"]}
    requires: {count: 1, users: [owner]}
`, a.target)
		if a.target == "feature" {
			config = `policy: {approval: [tests]}
approval_rules:
  - name: tests
    if:
      only_changed_files: {paths: ["^tests$"]}
    requires: {count: 0}`
		}
		body = fmt.Sprintf(`{"type":"file","content":%q}`, config)
	case "GET " + repo + "/compare/" + a.target + "...bbb":
		if a.truncated {
			const file = `{"filename":"config/a","status":"added","additions":1,"deletions":0}`
			body = `{"files":[` + strings.Repeat(file+",", 299) + file + `]}`
			break
		}
		body = `{"total_commits":2,"commits":[{"sha":"aaa","node_id":"a"},{"sha":"bbb","node_id":"b"}],
			"files":[{"filename":"config/a","status":"added","additions":1,"deletions":0},
				{"filename":"tests","status":"added","additions":1,"deletions":0}]}`
	case "GET " + repo + "/pulls/1/files":
		body = `[{"filename":"config/a","status":"added"}]`
	case "GET " + repo + "/pulls/2/files":
		body = `[{"filename":"tests","status":"added"}]`
	case "POST /graphql":
		var q struct {
			Variables struct {
				Number         int
				IDs            []string
				IncludeCommits bool
			}
		}
		require.NoError(a.t, json.NewDecoder(r.Body).Decode(&q))
		if q.Variables.IDs != nil {
			assert.Equal(a.t, []string{"a", "b"}, q.Variables.IDs)
			body = `{"data":{"nodes":[{"oid":"aaa"},{"oid":"bbb"}]}}`
			break
		}
		assert.Equal(a.t, a.pr.GetNumber(), q.Variables.Number)
		reviews, commits := "[]", "[]"
		if q.Variables.Number == 1 || a.approved {
			reviews = `[{"state":"APPROVED","author":{"login":"owner"}}]`
		}
		if q.Variables.IncludeCommits {
			commits = fmt.Sprintf(`[{"commit":{"oid":%q}}]`, head)
		}
		body = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"headRefOid":%q,"reviews":{"nodes":%s},"commits":{"nodes":%s}}}}}`, head, reviews, commits)
	case "POST " + repo + "/statuses/" + head:
		var status github.RepoStatus
		require.NoError(a.t, json.NewDecoder(r.Body).Decode(&status))
		a.statuses = append(a.statuses, status)
		body = "{}"
	default:
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}
