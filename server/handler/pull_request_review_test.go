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
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/policy-bot/policy/common"
	"github.com/stretchr/testify/assert"
)

func TestPullRequestReviewAffectsApproval(t *testing.T) {
	h := &PullRequestReview{}
	methods := []*common.Methods{{Comments: []string{"LGTM"}}}

	lgtm := "LGTM"
	needsWork := "needs more work"
	unrelated := "please add more tests"

	tests := []struct {
		name         string
		action       string
		state        string
		body         string
		originalBody *string
		want         bool
	}{
		{
			name:   "submitted comment approval",
			action: "submitted",
			state:  "COMMENTED",
			body:   lgtm,
			want:   true,
		},
		{
			name:         "edited away from approval phrase",
			action:       "edited",
			state:        "COMMENTED",
			body:         needsWork,
			originalBody: &lgtm,
			want:         true,
		},
		{
			name:         "edited into approval phrase",
			action:       "edited",
			state:        "COMMENTED",
			body:         lgtm,
			originalBody: &needsWork,
			want:         true,
		},
		{
			name:         "edited unrelated comment",
			action:       "edited",
			state:        "COMMENTED",
			body:         needsWork,
			originalBody: &unrelated,
			want:         false,
		},
		{
			name:   "ordinary approved review is not a comment match",
			action: "submitted",
			state:  "APPROVED",
			body:   lgtm,
			want:   false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			action := test.action
			state := test.state
			body := test.body
			event := github.PullRequestReviewEvent{
				Action: &action,
				Review: &github.PullRequestReview{
					State: &state,
					Body:  &body,
				},
			}
			if test.originalBody != nil {
				event.Changes = &github.EditChange{
					Body: &github.EditBody{From: test.originalBody},
				}
			}

			assert.Equal(t, test.want, h.affectsApproval(event, methods))
		})
	}
}
