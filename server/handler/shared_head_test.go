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
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/policy-bot/internal/githubtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pullsForCommitPath = "/repos/testorg/testrepo/commits/abc123/pulls"

	rulesetA = "policy-bot: ruleset:a"
	rulesetB = "policy-bot: ruleset:b"
)

type postedStatus struct{ context, state, description string }

func postedStatuses(r *statusRecorder) []postedStatus {
	var posted []postedStatus
	for _, s := range r.statuses {
		posted = append(posted, postedStatus{s.GetContext(), s.GetState(), s.GetDescription()})
	}
	return posted
}

func TestPostStatusHeadConflicts(t *testing.T) {
	const checkError = "Failed to check for pull requests sharing this head commit"

	tests := map[string]struct {
		StatusChecks []StatusCheckType
		Own          []string
		Siblings     map[string][]string
		Errs         map[string]error
		Pulls        string
		Expected     []postedStatus
		Lookups      []string
		PullsCount   int
	}{
		"noSiblings": {
			Own:   []string{rulesetA},
			Pulls: "pulls_for_commit_self.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "success", "approved"},
			},
			Lookups: []string{"main"},
		},
		"siblingsWithoutRulesetChecks": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": nil, "release/3.x": nil},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "success", "approved"},
			},
			Lookups: []string{"main", "release/2.x", "release/3.x"},
		},
		"siblingInDifferentRuleset": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": {rulesetB}, "release/3.x": nil},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "success", "approved"},
			},
		},
		"conflict": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": {rulesetA}, "release/3.x": nil},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "pending", "Head commit is shared with #43 (release/2.x); use a separate head commit per branch"},
			},
		},
		"conflictCaseVariant": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": {"policy-bot: ruleset:A"}, "release/3.x": nil},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "pending", "Head commit is shared with #43 (release/2.x); use a separate head commit per branch"},
			},
		},
		"multipleConflicts": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": {rulesetA}, "release/3.x": {rulesetA}},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "pending", "Head commit is shared with #43 (release/2.x) and 1 more; use a separate head commit per branch"},
			},
		},
		"partialOverlap": {
			Own:      []string{rulesetA, rulesetB},
			Siblings: map[string][]string{"release/2.x": {rulesetB}, "release/3.x": nil},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "success", "approved"},
				{rulesetB, "pending", "Head commit is shared with #43 (release/2.x); use a separate head commit per branch"},
			},
		},
		"filtersPullRequests": {
			// only the open draft from a fork into release/3.x shares the head
			// commit; other pull requests would conflict if they were not filtered
			Own:   []string{rulesetA},
			Pulls: "pulls_for_commit_mixed.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "pending", "Head commit is shared with #46 (release/3.x); use a separate head commit per branch"},
			},
			Lookups: []string{"main", "release/3.x"},
		},
		"paginated": {
			Own:      []string{rulesetA},
			Siblings: map[string][]string{"release/2.x": {rulesetA}},
			Pulls:    "pulls_for_commit_paginated.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "pending", "Head commit is shared with #43 (release/2.x); use a separate head commit per branch"},
			},
			PullsCount: 2,
		},
		"pageLimit": {
			Own:   []string{rulesetA},
			Pulls: "pulls_for_commit_endless.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "error", checkError},
			},
			PullsCount: maxSharedHeadPages,
		},
		"listError": {
			Own:   []string{rulesetA},
			Pulls: "server_error.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "error", checkError},
			},
			PullsCount: 1,
		},
		"siblingLookupError": {
			Own:      []string{rulesetA, rulesetB},
			Siblings: map[string][]string{"release/2.x": nil},
			Errs:     map[string]error{"release/3.x": errors.New("lookup failed")},
			Pulls:    "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{"policy-bot: main", "success", "approved"},
				{rulesetA, "error", checkError},
				{rulesetB, "error", checkError},
			},
		},
		"rulesetOnly": {
			StatusChecks: []StatusCheckType{StatusCheckRuleset},
			Own:          []string{rulesetA},
			Siblings:     map[string][]string{"release/2.x": {rulesetA}, "release/3.x": nil},
			Pulls:        "pulls_for_commit_siblings.yml",
			Expected: []postedStatus{
				{rulesetA, "pending", "Head commit is shared with #43 (release/2.x); use a separate head commit per branch"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			rp := &githubtest.ResponsePlayer{}
			statuses := recordStatuses(rp, statusesPath)
			pullsRule := rp.AddRule(githubtest.ExactPathMatcher(pullsForCommitPath), testResponses+test.Pulls)

			statusChecks := test.StatusChecks
			if statusChecks == nil {
				statusChecks = []StatusCheckType{StatusCheckBranch, StatusCheckRuleset}
			}
			rulesets := &fakeRulesetChecks{checks: test.Own, byBranch: test.Siblings, errs: test.Errs}

			ec := makeEvalContext(true)
			ec.Client = newTestClient(t, rp)
			ec.Options.StatusChecks = statusChecks
			ec.RulesetChecks = rulesets

			ec.PostStatus(context.Background(), "success", "approved")

			assert.Equal(t, test.Expected, postedStatuses(statuses))
			if test.Lookups != nil {
				assert.Equal(t, test.Lookups, rulesets.branches, "incorrect ruleset lookups")
			}
			if test.PullsCount > 0 {
				assert.Equal(t, test.PullsCount, pullsRule.Count, "incorrect pull request list requests")
			}
		})
	}
}

func TestPostStatusHeadConflictsOnlyForSuccess(t *testing.T) {
	tests := map[string]struct {
		StatusChecks []StatusCheckType
		State        string
	}{
		"pending":    {StatusChecks: []StatusCheckType{StatusCheckBranch, StatusCheckRuleset}, State: "pending"},
		"failure":    {StatusChecks: []StatusCheckType{StatusCheckBranch, StatusCheckRuleset}, State: "failure"},
		"error":      {StatusChecks: []StatusCheckType{StatusCheckBranch, StatusCheckRuleset}, State: "error"},
		"branchOnly": {StatusChecks: []StatusCheckType{StatusCheckBranch}, State: "success"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			rp := &githubtest.ResponsePlayer{}
			statuses := recordStatuses(rp, statusesPath)
			pullsRule := rp.AddRule(githubtest.ExactPathMatcher(pullsForCommitPath), testResponses+"pulls_for_commit_siblings.yml")

			ec := makeEvalContext(true)
			ec.Client = newTestClient(t, rp)
			ec.Options.StatusChecks = test.StatusChecks
			ec.RulesetChecks = &fakeRulesetChecks{checks: []string{rulesetA}}

			ec.PostStatus(context.Background(), test.State, "message")

			assert.Zero(t, pullsRule.Count, "pull requests should only be listed before posting success to ruleset checks")
			require.NotEmpty(t, statuses.statuses)
			for _, s := range statuses.statuses {
				assert.Equal(t, test.State, s.GetState())
			}
		})
	}
}

func TestConflictDescription(t *testing.T) {
	pull := func(number int, base string) *github.PullRequest {
		return &github.PullRequest{Number: &number, Base: &github.PullRequestBranch{Ref: &base}}
	}
	const suffix = "; use a separate head commit per branch"

	t.Run("short", func(t *testing.T) {
		desc := conflictDescription([]*github.PullRequest{pull(43, "release/2.x")})
		assert.Equal(t, "Head commit is shared with #43 (release/2.x)"+suffix, desc)
	})

	t.Run("long", func(t *testing.T) {
		base := "release/" + strings.Repeat("ü", 200)
		desc := conflictDescription([]*github.PullRequest{pull(43, base), pull(44, "release/3.x")})

		assert.Equal(t, maxStatusDescription, utf8.RuneCountInString(desc))
		assert.True(t, utf8.ValidString(desc), "description should not split characters")
		assert.True(t, strings.HasPrefix(desc, "Head commit is shared with #43 (release/"))
		assert.True(t, strings.HasSuffix(desc, "…) and 1 more"+suffix))
	})
}
