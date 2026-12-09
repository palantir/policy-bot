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
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

const (
	// maxSharedHeadPages limits the pages of pull requests listed for a head
	// commit. Exceeding it is an error, so the check fails closed.
	maxSharedHeadPages = 10

	// maxStatusDescription is the maximum length of a commit status description.
	maxStatusDescription = 140
)

// headConflicts splits contexts into those that can be posted as successful and
// those held back because another open pull request with the same head commit
// targets a different branch that requires them, with the state and description
// to post to the held contexts instead. Ruleset checks are shared by all
// branches in a ruleset, so a success posted for this pull request would also
// satisfy the other pull request. If the check fails, all of the contexts are
// held with an error.
func (ec *EvalContext) headConflicts(ctx context.Context, contexts []string) (allowed, held []string, state, description string) {
	fail := func(err error) ([]string, []string, string, string) {
		zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to check for pull requests sharing the head commit")
		return nil, contexts, "error", "Failed to check for pull requests sharing this head commit"
	}

	siblings, err := ec.sharedHeadPulls(ctx)
	if err != nil {
		return fail(err)
	}

	owner := ec.PullContext.RepositoryOwner()
	repo := ec.PullContext.RepositoryName()

	// the conflicting pull requests and the checks they require
	var conflicts []*github.PullRequest
	var required []string
	checksByBase := make(map[string][]string)
	for _, pr := range siblings {
		base := pr.GetBase().GetRef()
		checks, ok := checksByBase[base]
		if !ok {
			if checks, err = ec.RulesetChecks.RequiredChecks(ctx, ec.Client, owner, repo, base); err != nil {
				return fail(errors.Wrapf(err, "failed to find ruleset status checks for pull request #%d", pr.GetNumber()))
			}
			checksByBase[base] = checks
		}
		if slices.ContainsFunc(contexts, func(c string) bool { return slices.Contains(checks, c) }) {
			conflicts = append(conflicts, pr)
			required = append(required, checks...)
		}
	}
	if len(conflicts) == 0 {
		return contexts, nil, "", ""
	}

	for _, c := range contexts {
		if slices.Contains(required, c) {
			held = append(held, c)
		} else {
			allowed = append(allowed, c)
		}
	}
	description = conflictDescription(conflicts)
	zerolog.Ctx(ctx).Info().Strs("contexts", held).Msgf("Not posting success: %s", description)
	return allowed, held, "pending", description
}

// sharedHeadPulls returns the other open pull requests in the repository with
// the same head commit and a different base branch, including drafts and pull
// requests from forks.
func (ec *EvalContext) sharedHeadPulls(ctx context.Context) ([]*github.PullRequest, error) {
	owner := ec.PullContext.RepositoryOwner()
	repo := ec.PullContext.RepositoryName()
	sha := ec.PullContext.HeadSHA()
	number := ec.PullContext.Number()
	base, _ := ec.PullContext.Branches()

	var pulls []*github.PullRequest
	opts := &github.ListOptions{PerPage: 100}
	for pages := 1; ; pages++ {
		prs, res, err := ec.Client.PullRequests.ListPullRequestsWithCommit(ctx, owner, repo, sha, opts)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list pull requests for commit %.10s", sha)
		}

		for _, pr := range prs {
			// the list includes pull requests that contain the commit, not just
			// those with the commit as their head
			if pr.GetState() != "open" || pr.GetHead().GetSHA() != sha {
				continue
			}
			if pr.GetNumber() == number || pr.GetBase().GetRef() == base {
				continue
			}
			// pull requests into other repositories can't use this repository's statuses
			baseRepo := pr.GetBase().GetRepo()
			if !strings.EqualFold(baseRepo.GetOwner().GetLogin(), owner) || !strings.EqualFold(baseRepo.GetName(), repo) {
				continue
			}
			if !slices.ContainsFunc(pulls, func(p *github.PullRequest) bool { return p.GetNumber() == pr.GetNumber() }) {
				pulls = append(pulls, pr)
			}
		}

		if res.NextPage == 0 {
			return pulls, nil
		}
		if pages == maxSharedHeadPages {
			return nil, errors.Errorf("more than %d pages of pull requests for commit %.10s", maxSharedHeadPages, sha)
		}
		opts.Page = res.NextPage
	}
}

// conflictDescription describes the pull requests that share the head commit,
// shortening the branch name if needed to fit in a status description.
func conflictDescription(pulls []*github.PullRequest) string {
	first := pulls[0]

	prefix := fmt.Sprintf("Head commit is shared with #%d (", first.GetNumber())
	suffix := "); use a separate head commit per branch"
	if n := len(pulls) - 1; n > 0 {
		suffix = fmt.Sprintf(") and %d more; use a separate head commit per branch", n)
	}

	branch := first.GetBase().GetRef()
	room := maxStatusDescription - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
	if utf8.RuneCountInString(branch) > room {
		branch = string([]rune(branch)[:max(room-1, 0)]) + "…"
	}
	return prefix + branch + suffix
}
