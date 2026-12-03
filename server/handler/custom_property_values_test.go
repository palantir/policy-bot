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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCustomPropertyValuesHandles(t *testing.T) {
	h := &CustomPropertyValues{}
	assert.Equal(t, []string{"custom_property_values"}, h.Handles())
}

func TestCustomPropertyValuesIgnoresNonUpdateActions(t *testing.T) {
	h := &CustomPropertyValues{}
	require.NoError(t, h.Handle(context.Background(), "custom_property_values", "delivery-id", []byte(`{"action":"created"}`)))
}

func TestCustomPropertyValuesRejectsMalformedPayload(t *testing.T) {
	h := &CustomPropertyValues{}
	require.Error(t, h.Handle(context.Background(), "custom_property_values", "delivery-id", []byte("{")))
}

func TestEvaluateOpenPullRequestsPaginatesAndContinuesAfterFailure(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/testorg/testrepo/pulls", r.URL.Path)
		assert.Equal(t, "open", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", fmt.Sprintf("<%s/repos/testorg/testrepo/pulls?state=open&page=2&per_page=100>; rel=\"next\"", server.URL))
			_, _ = w.Write([]byte(`[{"number":1,"state":"open"}]`))
		case "2":
			_, _ = w.Write([]byte(`[{"number":2,"state":"open"}]`))
		default:
			t.Errorf("unexpected page query: %q", r.URL.Query().Get("page"))
			http.Error(w, "unexpected page", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	baseURL := server.URL + "/"
	client, err := github.NewClient(github.WithURLs(&baseURL, nil))
	require.NoError(t, err)

	var evaluated []int
	err = evaluateOpenPullRequests(context.Background(), client, "testorg", "testrepo", func(pr *github.PullRequest) error {
		evaluated = append(evaluated, pr.GetNumber())
		if pr.GetNumber() == 1 {
			return fmt.Errorf("simulated evaluation failure")
		}
		return nil
	})

	require.Error(t, err)
	assert.Equal(t, []int{1, 2}, evaluated)
	assert.Contains(t, err.Error(), "failed to evaluate 1 pull requests")
}
