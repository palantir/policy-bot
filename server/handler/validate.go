// Copyright 2019 Palantir Technologies, Inc.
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
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/palantir/go-baseapp/baseapp"
	"github.com/palantir/go-githubapp/appconfig"
	"github.com/palantir/policy-bot/version"
	"github.com/rs/zerolog"
)

type ValidateCheck struct {
	Message string `json:"message"`
	Version string `json:"version"`
}

type Validator struct {
	Base
}

func Validate() http.Handler {
	return &Validator{}
}

var (
	errLoadValidationParent    = errors.New("unable to load configured parent policy")
	errInvalidValidationParent = errors.New("configured parent policy is invalid")
)

func (h *Validator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	zerolog.Ctx(ctx).Info().Msg("Attempting to validate policy file")
	check := ValidateCheck{Version: version.GetVersion()}

	requestPolicy, err := io.ReadAll(r.Body)
	if err != nil {
		check.Message = "Unable to read policy file buffer"
		baseapp.WriteJSON(w, http.StatusInternalServerError, &check)
		return
	}

	switch err := h.validatePolicy(ctx, requestPolicy); err {
	case nil:
		check.Message = "Policy file is valid"
		baseapp.WriteJSON(w, http.StatusOK, &check)
	case errLoadValidationParent, errInvalidValidationParent:
		check.Message = err.Error()
		baseapp.WriteJSON(w, http.StatusBadGateway, &check)
	default:
		check.Message = fmt.Sprintf("Policy is invalid. '%s'.", err)
		baseapp.WriteJSON(w, http.StatusUnprocessableEntity, &check)
	}
}

func (h *Validator) validatePolicy(ctx context.Context, requestPolicy []byte) error {
	remoteRef, err := appconfig.YAMLRemoteRefParser("", requestPolicy)
	if err != nil || remoteRef != nil {
		return err
	}

	child, err := parsePolicyFile(requestPolicy, nil)
	if err != nil {
		return err
	}
	if ref := child.ApprovalExtends(); ref != nil && h.PullOpts != nil {
		if !slices.Contains(h.PullOpts.ValidationParents, *ref) {
			return errors.New("approval_extends parent is not configured for validation")
		}
		logger := zerolog.Ctx(ctx).With().Interface("validation_parent", ref).Logger()
		parent, err := loadConfigWithRetry(ctx, func() (appconfig.Config, error) {
			return h.loadParent(ctx, *ref)
		})
		if err != nil {
			logger.Error().Err(err).Msg("Failed to load validation parent")
			return errLoadValidationParent
		}
		parsed, err := parsePolicyFile(parent.Content, nil)
		if err != nil {
			logger.Error().Err(err).Msg("Failed to parse validation parent")
			return errInvalidValidationParent
		}
		if parsed.ApprovalExtends() != nil {
			logger.Error().Msg("Validation parent must not extend another policy")
			return errInvalidValidationParent
		}
		child = child.Extend(parsed)
	}
	_, err = child.Resolve()
	return err
}

func (h *Validator) loadParent(ctx context.Context, ref appconfig.RemoteRef) (appconfig.Config, error) {
	owner, repo, err := ref.SplitRemote()
	if err != nil {
		return appconfig.Config{}, err
	}
	installation, err := h.Installations.GetByRepository(ctx, owner, repo)
	if err != nil {
		return appconfig.Config{}, err
	}
	client, err := h.NewInstallationClient(installation.ID)
	if err != nil {
		return appconfig.Config{}, err
	}
	return h.ConfigFetcher.Loader.LoadRemoteRef(ctx, client, owner, ref)
}
