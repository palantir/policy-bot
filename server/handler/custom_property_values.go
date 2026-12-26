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
	"encoding/json"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/palantir/policy-bot/policy/common"
	"github.com/palantir/policy-bot/pull"
	"github.com/pkg/errors"
)

type CustomPropertyValues struct {
	Base
}

func (h *CustomPropertyValues) Handles() []string { return []string{"custom_property_values"} }

// Handle re-evaluates open pull requests when repository custom property values change.
func (h *CustomPropertyValues) Handle(ctx context.Context, eventType, deliveryID string, payload []byte) error {
	var event github.CustomPropertyValuesEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return errors.Wrap(err, "failed to parse custom property values event payload")
	}

	if event.GetAction() != "updated" {
		return nil
	}

	repo := event.GetRepo()
	if repo == nil {
		return errors.New("custom property values event is missing repository")
	}
	if event.GetInstallation() == nil {
		return errors.New("custom property values event is missing installation")
	}

	ownerName := repo.GetOwner().GetLogin()
	repoName := repo.GetName()
	if ownerName == "" || repoName == "" {
		return errors.New("custom property values event is missing repository owner or name")
	}

	installationID := githubapp.GetInstallationIDFromEvent(&event)
	client, err := h.NewInstallationClient(installationID)
	if err != nil {
		return err
	}

	ctx, logger := githubapp.PrepareRepoContext(ctx, installationID, repo)
	logger.Debug().Msg("Repository custom property values changed; re-evaluating open pull requests")

	return evaluateOpenPullRequests(ctx, client, ownerName, repoName, func(pr *github.PullRequest) error {
		err := h.Evaluate(ctx, installationID, common.TriggerCustomPropertyValues, pull.Locator{
			Owner:  ownerName,
			Repo:   repoName,
			Number: pr.GetNumber(),
			Value:  pr,
		})
		if err != nil {
			logger.Error().Err(err).Msgf("Failed to evaluate pull request '%d' after custom property values changed", pr.GetNumber())
		}
		return err
	})
}

// evaluateOpenPullRequests evaluates every open pull request in a repository.
// It continues after individual evaluation failures so one problematic pull request
// does not prevent the remaining pull requests from being refreshed.
func evaluateOpenPullRequests(ctx context.Context, client *github.Client, owner, repo string, evaluate func(*github.PullRequest) error) error {
	opts := &github.PullRequestListOptions{
		State: "open",
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	}

	evaluationFailures := 0
	for {
		pullRequests, response, err := client.PullRequests.List(ctx, owner, repo, opts)
		if err != nil {
			return errors.Wrapf(err, "failed to list open pull requests in %s/%s", owner, repo)
		}

		for _, pr := range pullRequests {
			if err := evaluate(pr); err != nil {
				evaluationFailures++
			}
		}

		if response.NextPage == 0 {
			break
		}
		opts.Page = response.NextPage
	}

	if evaluationFailures > 0 {
		return errors.Errorf("failed to evaluate %d pull requests after custom property values changed", evaluationFailures)
	}
	return nil
}
