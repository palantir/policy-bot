// Copyright 2022 Palantir Technologies, Inc.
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

	"github.com/google/go-github/v93/github"
	"github.com/palantir/policy-bot/policy"
	"github.com/palantir/policy-bot/policy/common"
	"github.com/palantir/policy-bot/pull"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/shurcooL/githubv4"
)

// EvalContext contains common fields and methods used to evaluate policy
// requests. Handlers construct an EvalContext once they decide to handle a
// request or event, then call the appropriate methods for each stage of
// evaluation. Handlers with no special requirements can simply call Evaluate.
type EvalContext struct {
	Client   *github.Client
	V4Client *githubv4.Client

	Options   *PullEvaluationOptions
	PublicURL string

	// RulesetChecks finds the ruleset checks to post when ruleset status
	// checks are enabled.
	RulesetChecks RulesetChecks

	PullContext pull.Context
	Config      FetchedConfig
}

// Evaluate runs the full process for evaluating a pull request.
func (ec *EvalContext) Evaluate(ctx context.Context, trigger common.Trigger) error {
	return ec.evaluate(ctx, trigger, false)
}

// EvaluateBaseChange evaluates a pull request whose base branch changed. When
// ruleset checks are enabled, it first posts a pending status: ruleset checks
// are shared by all branches in a ruleset, so a check posted for the previous
// base may already be successful for the new base until evaluation completes.
func (ec *EvalContext) EvaluateBaseChange(ctx context.Context) error {
	return ec.evaluate(ctx, common.TriggerAll, ec.Options.HasStatusCheck(StatusCheckRuleset))
}

func (ec *EvalContext) evaluate(ctx context.Context, trigger common.Trigger, postPending bool) error {
	evaluator, err := ec.ParseConfig(ctx, trigger)
	if err != nil {
		return err
	}
	if evaluator == nil {
		return nil
	}

	if postPending {
		ec.PostStatus(ctx, "pending", "Re-evaluating after base branch change")
	}

	result, err := ec.EvaluatePolicy(ctx, evaluator)
	if err != nil {
		return err
	}

	ec.RunPostEvaluateActions(ctx, result, trigger)
	return nil
}

// ParseConfig reports policy loading or validation errors and returns the policy
// if it exists, is valid, and requires evaluation for the trigger.
func (ec *EvalContext) ParseConfig(ctx context.Context, trigger common.Trigger) (*policy.ParsedPolicy, error) {
	logger := zerolog.Ctx(ctx)

	fc := ec.Config
	switch {
	case fc.LoadError != nil:
		logger.Warn().Err(fc.LoadError).Bool("seen_policy", fc.SeenPolicy).Msgf("Error loading %s", fc.PolicyLocation())

		// If policy-bot has never seen a policy file for this base branch
		// then suppress the failing status, except for shared ruleset checks.
		msg := fmt.Sprintf("Error loading policy from %s", fc.Sources[0].Source)
		if fc.SeenPolicy {
			ec.PostStatus(ctx, "error", msg)
		} else {
			ec.postRulesetError(ctx, msg)
		}
		return nil, errors.Wrapf(fc.LoadError, "failed to load %s", fc.PolicyLocation())

	case fc.ParseError != nil:
		logger.Warn().Err(fc.ParseError).Msg("Invalid policy configuration")

		ec.PostStatus(ctx, "error", fmt.Sprintf("Invalid policy %s", fc.Sources[0]))
		return nil, errors.WithStack(fc.ParseError)

	case fc.Policy == nil:
		logger.Debug().Msg("No policy defined for repository")
		base, _ := ec.PullContext.Branches()
		ec.postRulesetError(ctx, fmt.Sprintf("No policy found for %s", base))
		return nil, nil
	}

	policyTrigger := fc.Policy.Trigger()
	if !trigger.Matches(policyTrigger) {
		logger.Debug().
			Str("event_trigger", trigger.String()).
			Str("policy_trigger", policyTrigger.String()).
			Msg("No evaluation necessary for this trigger, skipping")
		return nil, nil
	}
	return fc.Policy, nil
}

// EvaluatePolicy evaluates the policy for a PR and generates a result. The
// evaluator must be non-nil, meaning callers should check the output of
// ParseConfig before calling this method.
func (ec *EvalContext) EvaluatePolicy(ctx context.Context, evaluator common.Evaluator) (common.Result, error) {
	logger := zerolog.Ctx(ctx)

	result := evaluator.Evaluate(ctx, ec.PullContext)
	if result.Error != nil {
		source := ec.Config.Sources[0]
		msg := fmt.Sprintf("Error evaluating policy in %s: %s", source.Source, source.Path)
		logger.Warn().Err(result.Error).Msg(msg)

		ec.PostStatus(ctx, "error", msg)
		return result, result.Error
	}

	statusDescription := result.StatusDescription

	var statusState string
	switch result.Status {
	case common.StatusApproved:
		statusState = "success"
	case common.StatusDisapproved:
		statusState = "failure"
	case common.StatusPending:
		statusState = "pending"
	case common.StatusSkipped:
		statusState = "error"
		statusDescription = "All rules were skipped. At least one rule must match."
	default:
		err := errors.Errorf("Evaluation resulted in unexpected status: %s", result.Status)
		return result, err
	}

	ec.PostStatus(ctx, statusState, statusDescription)
	return result, nil
}

// RunPostEvaluateActions executes additional actions that should happen after
// evaluation completes, like assigning reviewers or dismissing reviews. These
// actions happen after a status is posted to GitHub for the main evaluation.
//
// Post-evaluate actions are best effort, so this function logs failures
// instead of returning an error.
func (ec *EvalContext) RunPostEvaluateActions(ctx context.Context, result common.Result, trigger common.Trigger) {
	logger := zerolog.Ctx(ctx)

	if err := ec.requestReviewsForResult(ctx, trigger, result); err != nil {
		logger.Error().Err(err).Msg("Failed to request reviewers")
	}

	if err := ec.dismissStaleReviewsForResult(ctx, result); err != nil {
		logger.Error().Err(err).Msg("Failed to dismiss stale reviews")
	}
}

// statusUpdate is a status to post for the evaluated PR.
type statusUpdate struct {
	context     string
	state       string
	description string
}

// PostStatus posts a status for the evaluated PR to every enabled status
// context. If there are no contexts, nothing is posted.
func (ec *EvalContext) PostStatus(ctx context.Context, state, message string) {
	ec.postStatuses(ctx, ec.planStatuses(ctx, state, message, true))
}

// postRulesetError posts an error to the ruleset checks of a base branch that
// has no usable policy. Ruleset checks are shared by all branches in a ruleset,
// so otherwise a success posted for another branch on the same commit could
// satisfy this one. The per-branch check is not posted.
func (ec *EvalContext) postRulesetError(ctx context.Context, message string) {
	ec.postStatuses(ctx, ec.planStatuses(ctx, "error", message, false))
}

// planStatuses returns the statuses to post for the PR to report state and
// message on every enabled status context. If includeBranch is false, only the
// ruleset contexts are included. Nothing is planned for PRs that are not open.
func (ec *EvalContext) planStatuses(ctx context.Context, state, message string, includeBranch bool) []statusUpdate {
	logger := zerolog.Ctx(ctx)

	if !ec.PullContext.IsOpen() {
		logger.Info().Msg("Skipping status update because PR state is not open")
		return nil
	}

	var updates []statusUpdate
	if includeBranch && ec.Options.HasStatusCheck(StatusCheckBranch) {
		base, _ := ec.PullContext.Branches()
		updates = append(updates, statusUpdate{ec.Options.BranchStatusContext(base), state, message})
		if ec.Options.PostInsecureStatusChecks {
			updates = append(updates, statusUpdate{ec.Options.StatusCheckContext, state, message})
		}
	}
	if ec.Options.HasStatusCheck(StatusCheckRuleset) {
		updates = append(updates, ec.planRulesetStatuses(ctx, state, message)...)
	}

	if len(updates) == 0 {
		base, _ := ec.PullContext.Branches()
		logger.Debug().Msgf("No status checks to post for base branch %q", base)
	}
	return updates
}

// planRulesetStatuses returns the statuses to post to the ruleset contexts of
// the PR's base branch. A ruleset context gets a state other than the requested
// success if a success could satisfy another branch:
//
//   - If the ruleset lookup fails, success isn't posted to any ruleset context.
//     Any other state replaces the ruleset statuses already on the head commit,
//     so that a disapproval or revoked approval does not leave a stale success.
//   - Contexts that another open PR with the same head commit needs get the
//     state from headConflicts.
func (ec *EvalContext) planRulesetStatuses(ctx context.Context, state, message string) []statusUpdate {
	contexts, err := ec.rulesetContexts(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to find ruleset status checks")
		if state == "success" {
			return nil
		}
		contexts = ec.previousRulesetContexts(ctx)
	}

	var held []string
	var heldState, heldDescription string
	if state == "success" && len(contexts) > 0 {
		held, heldState, heldDescription = ec.headConflicts(ctx, contexts)
	}

	var updates []statusUpdate
	for _, c := range contexts {
		if slices.ContainsFunc(updates, func(u statusUpdate) bool { return u.context == c }) {
			continue
		}
		if slices.Contains(held, c) {
			updates = append(updates, statusUpdate{c, heldState, heldDescription})
		} else {
			updates = append(updates, statusUpdate{c, state, message})
		}
	}
	return updates
}

// postStatuses posts each status for the evaluated PR.
func (ec *EvalContext) postStatuses(ctx context.Context, updates []statusUpdate) {
	logger := zerolog.Ctx(ctx)

	owner := ec.PullContext.RepositoryOwner()
	repo := ec.PullContext.RepositoryName()
	sha := ec.PullContext.HeadSHA()

	publicURL := strings.TrimSuffix(ec.PublicURL, "/")
	detailsURL := fmt.Sprintf("%s/details/%s/%s/%d", publicURL, owner, repo, ec.PullContext.Number())

	for _, u := range updates {
		status := github.RepoStatus{
			Context:     new(u.context),
			State:       new(u.state),
			Description: new(u.description),
			TargetURL:   &detailsURL,
		}
		if err := PostStatus(ctx, ec.Client, owner, repo, sha, status); err != nil {
			logger.Err(err).Msg("Failed to post repo status")
		}
	}
}

// rulesetContexts returns the ruleset checks to post for the pull request's
// base branch.
func (ec *EvalContext) rulesetContexts(ctx context.Context) ([]string, error) {
	if ec.RulesetChecks == nil {
		return nil, errors.New("ruleset status checks are enabled but no ruleset lookup is configured")
	}
	owner := ec.PullContext.RepositoryOwner()
	repo := ec.PullContext.RepositoryName()
	base, _ := ec.PullContext.Branches()
	return ec.RulesetChecks.RequiredChecks(ctx, ec.Client, owner, repo, base)
}

// previousRulesetContexts returns the sorted ruleset contexts that already have
// a status on the head commit, for use when the ruleset lookup fails. Statuses
// are matched by prefix only, because posting a state other than success is
// safe regardless of who posted before.
func (ec *EvalContext) previousRulesetContexts(ctx context.Context) []string {
	owner := ec.PullContext.RepositoryOwner()
	repo := ec.PullContext.RepositoryName()
	sha := ec.PullContext.HeadSHA()
	prefix := RulesetContext(ec.Options.StatusCheckContext, "")

	var previous []string
	opts := &github.ListOptions{PerPage: 100}
	for {
		combined, res, err := ec.Client.Repositories.GetCombinedStatus(ctx, owner, repo, sha, opts)
		if err != nil {
			zerolog.Ctx(ctx).Error().Err(err).Msg("Failed to find previous ruleset status checks")
			return nil
		}
		for _, s := range combined.Statuses {
			if c := s.GetContext(); strings.HasPrefix(c, prefix) {
				previous = append(previous, c)
			}
		}
		if res.NextPage == 0 {
			break
		}
		opts.Page = res.NextPage
	}

	slices.Sort(previous)
	return previous
}
