// Copyright 2018 Palantir Technologies, Inc.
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

package pull

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/shurcooL/githubv4"
)

const (
	// MaxPullRequestFiles is the max number of files returned by GitHub
	// https://developer.github.com/v3/pulls/#list-pull-requests-files
	MaxPullRequestFiles = 3000

	// MaxPullRequestCommits is the max number of commits returned by GitHub
	// https://developer.github.com/v3/pulls/#list-commits-on-a-pull-request
	MaxPullRequestCommits = 250
)

// Locator identifies a pull request and optionally contains a full or partial
// pull request object.
type Locator struct {
	Owner  string
	Repo   string
	Number int

	Value *github.PullRequest

	// UseStackBase evaluates native stacked pull requests against the branch
	// the entire stack targets. The default is the immediate base branch.
	UseStackBase bool

	// SimulatedStackBase overrides a native stack's target during simulation.
	SimulatedStackBase string
}

type TemporaryError struct {
	error string
}

func (te *TemporaryError) Error() string {
	return te.error
}

// IsComplete returns true if the locator contains a pull request object with
// all required fields.
func (loc Locator) IsComplete() bool {
	switch {
	case loc.Value == nil:
	case loc.Value.Draft == nil:
	case loc.Value.GetTitle() == "":
	case loc.Value.GetCreatedAt().IsZero():
	case loc.Value.GetState() == "":
	case loc.Value.GetUser().GetLogin() == "":
	case loc.Value.GetBase().GetRef() == "":
	case loc.Value.GetBase().GetRepo().GetID() == 0:
	case loc.Value.GetHead().GetSHA() == "":
	case loc.Value.GetHead().GetRef() == "":
	case loc.Value.GetHead().GetRepo().GetID() == 0:
	case loc.Value.GetHead().GetRepo().GetName() == "":
	case loc.Value.GetHead().GetRepo().GetOwner().GetLogin() == "":
	case loc.Value.GetChangedFiles() == 0:
	default:
		return true
	}
	return false
}

// loadStackBase fills in incomplete locators via REST. Querying a stack
// field in GraphQL would break GitHub Enterprise versions without stacks.
func (loc *Locator) loadStackBase(ctx context.Context, client *github.Client) (string, error) {
	base, err := stackBaseRef(loc.Value)
	if err != nil || loc.IsComplete() {
		return base, err
	}
	pr, _, err := client.PullRequests.Get(ctx, loc.Owner, loc.Repo, loc.Number)
	if err != nil {
		return "", errors.Wrap(err, "failed to load pull request details")
	}
	if pr.GetBase().GetRef() == "" || pr.GetHead().GetSHA() == "" {
		return "", errors.New("pull request is missing its base branch or head SHA")
	}
	loc.Value = pr
	return stackBaseRef(pr)
}

func stackBaseRef(pr *github.PullRequest) (string, error) {
	stack := pr.GetStack()
	if stack == nil {
		return "", nil
	}
	if stack.Base == nil || strings.TrimSpace(stack.Base.Ref) == "" {
		return "", errors.New("pull request stack is missing its base branch")
	}
	return stack.Base.Ref, nil
}

// toV4 converts a full REST response or requests missing fields from GraphQL.
func (loc Locator) toV4(ctx context.Context, client *githubv4.Client) (*v4PullRequest, error) {
	if !loc.UseStackBase && !loc.IsComplete() {
		var q struct {
			Repository struct {
				PullRequest v4PullRequest `graphql:"pullRequest(number: $number)"`
			} `graphql:"repository(owner: $owner, name: $name)"`
		}
		qvars := map[string]any{
			"owner":  githubv4.String(loc.Owner),
			"name":   githubv4.String(loc.Repo),
			"number": githubv4.Int(loc.Number),
		}
		if err := client.Query(ctx, &q, qvars); err != nil {
			return nil, errors.Wrap(err, "failed to load pull request details")
		}
		return &q.Repository.PullRequest, nil
	}

	var v4 v4PullRequest
	v4.Title = loc.Value.GetTitle()
	v4.Author.Login = loc.Value.GetUser().GetLogin()
	v4.CreatedAt = loc.Value.GetCreatedAt().Time
	v4.State = loc.Value.GetState()
	v4.IsCrossRepository = loc.Value.GetHead().GetRepo().GetID() != loc.Value.GetBase().GetRepo().GetID()
	v4.HeadRefOID = loc.Value.GetHead().GetSHA()
	v4.HeadRefName = loc.Value.GetHead().GetRef()
	v4.HeadRepository.Name = loc.Value.GetHead().GetRepo().GetName()
	v4.HeadRepository.Owner.Login = loc.Value.GetHead().GetRepo().GetOwner().GetLogin()
	v4.BaseRefName = loc.Value.GetBase().GetRef()
	v4.BaseRepository.DatabaseID = loc.Value.GetBase().GetRepo().GetID()
	v4.IsDraft = loc.Value.GetDraft()
	v4.ChangedFiles = loc.Value.GetChangedFiles()
	return &v4, nil
}

// GitHubContext is a Context implementation that gets information from GitHub.
// A new instance must be created for each request.
type GitHubContext struct {
	MembershipContext

	ctx         context.Context
	client      *github.Client
	v4client    *githubv4.Client
	globalCache GlobalCache

	evalTimestamp time.Time

	owner     string
	repo      string
	number    int
	pr        *v4PullRequest
	stackBase string

	// cached fields
	files                      []*File
	stackComparison            *github.CommitsComparison
	commits                    []*Commit
	comments                   []*Comment
	reviews                    []*Review
	reviewers                  []*Reviewer
	collaborators              map[Permission][]*Collaborator
	permissions                map[string]Permission
	teams                      map[string]Permission
	statuses                   map[string]string
	labels                     []string
	pushedAt                   map[string]time.Time
	workflowRuns               map[string][]string
	repositoryCustomProperties map[string]CustomProperty
}

// NewGitHubContext creates a new pull.Context that makes GitHub requests to
// obtain information. It caches responses for the lifetime of the context. The
// pull request passed to the context must contain at least the base repository
// and the number or the function panics.
func NewGitHubContext(
	ctx context.Context,
	mbrCtx MembershipContext,
	globalCache GlobalCache,
	client *github.Client,
	v4client *githubv4.Client,
	loc Locator,
) (Context, error) {
	if loc.Owner == "" || loc.Repo == "" || loc.Number == 0 {
		panic("pull request object does not contain full identifying information")
	}

	var stackBase string
	if loc.UseStackBase {
		var err error
		stackBase, err = loc.loadStackBase(ctx, client)
		if err != nil {
			return nil, err
		}
		if stackBase != "" && loc.SimulatedStackBase != "" {
			stackBase = loc.SimulatedStackBase
		}
	}
	pr, err := loc.toV4(ctx, v4client)
	if err != nil {
		return nil, err
	}

	return &GitHubContext{
		MembershipContext: mbrCtx,

		ctx:         ctx,
		client:      client,
		v4client:    v4client,
		globalCache: globalCache,

		evalTimestamp: time.Now(),

		owner:     loc.Owner,
		repo:      loc.Repo,
		number:    loc.Number,
		pr:        pr,
		stackBase: stackBase,
	}, nil
}

func (ghc *GitHubContext) EvaluationTimestamp() time.Time {
	return ghc.evalTimestamp
}

func (ghc *GitHubContext) RepositoryOwner() string {
	return ghc.owner
}

func (ghc *GitHubContext) RepositoryName() string {
	return ghc.repo
}

func (ghc *GitHubContext) RepositoryCustomProperties() (map[string]CustomProperty, error) {
	if ghc.repositoryCustomProperties == nil {
		if err := ghc.loadRepositoryCustomProperties(); err != nil {
			return nil, err
		}
	}

	return ghc.repositoryCustomProperties, nil
}

func (ghc *GitHubContext) loadRepositoryCustomProperties() error {
	values, _, err := ghc.client.Repositories.GetAllCustomPropertyValues(ghc.ctx, ghc.owner, ghc.repo)
	if err != nil {
		return errors.Wrap(err, "failed to load repository custom properties")
	}

	ghc.repositoryCustomProperties = make(map[string]CustomProperty)
	for _, value := range values {
		var result CustomProperty
		if value.Value == nil {
			continue
		} else if strValue, ok := value.Value.(string); ok {
			result = CustomProperty{String: &strValue}
		} else if arrValue, ok := value.Value.([]string); ok {
			result = CustomProperty{Array: arrValue}
		} else {
			return errors.Errorf("unexpected type for custom property %s: %T", value.PropertyName, value.Value)
		}
		ghc.repositoryCustomProperties[value.PropertyName] = result
	}

	return nil
}

func (ghc *GitHubContext) Number() int {
	return ghc.number
}

func (ghc *GitHubContext) Title() string {
	return ghc.pr.Title
}

type v4PullRequestWithEditedAt struct {
	Author       v4Actor
	CreatedAt    time.Time
	LastEditedAt time.Time
	Body         string
}

func (ghc *GitHubContext) Body() (*Body, error) {
	var q struct {
		Repository struct {
			PullRequest v4PullRequestWithEditedAt `graphql:"pullRequest(number: $number)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	qvars := map[string]any{
		"owner":  githubv4.String(ghc.owner),
		"name":   githubv4.String(ghc.repo),
		"number": githubv4.Int(ghc.number),
	}
	if err := ghc.v4client.Query(ghc.ctx, &q, qvars); err != nil {
		return nil, errors.Wrap(err, "failed to load pull request details")
	}
	graphqlResponse := &q.Repository.PullRequest

	return &Body{
		Body:         graphqlResponse.Body,
		CreatedAt:    graphqlResponse.CreatedAt,
		Author:       graphqlResponse.Author.GetV3Login(),
		LastEditedAt: graphqlResponse.LastEditedAt,
	}, nil
}

func (ghc *GitHubContext) Author() string {
	return ghc.pr.Author.GetV3Login()
}

func (ghc *GitHubContext) CreatedAt() time.Time {
	return ghc.pr.CreatedAt
}

func (ghc *GitHubContext) IsOpen() bool {
	return strings.ToLower(ghc.pr.State) == "open"
}

func (ghc *GitHubContext) IsClosed() bool {
	return strings.ToLower(ghc.pr.State) == "closed"
}

func (ghc *GitHubContext) HeadSHA() string {
	return ghc.pr.HeadRefOID
}

func (ghc *GitHubContext) IsDraft() bool {
	return ghc.pr.IsDraft
}

// Branches returns the names of the base and head branch. If the head branch
// is from another repository (it is a fork) then the branch name is
// `owner:branchName`.
func (ghc *GitHubContext) Branches() (base string, head string) {
	base = ghc.pr.BaseRefName
	if ghc.stackBase != "" {
		base = ghc.stackBase
	}
	head = ghc.pr.HeadRefName
	if ghc.pr.IsCrossRepository {
		head = ghc.pr.HeadRepository.Owner.Login + ":" + head
	}
	return
}

func (ghc *GitHubContext) comparesStackTarget() bool {
	return ghc.stackBase != "" && ghc.stackBase != ghc.pr.BaseRefName
}

func (ghc *GitHubContext) loadStackComparison() (*github.CommitsComparison, error) {
	if ghc.stackComparison == nil {
		comparison, _, err := ghc.client.Repositories.CompareCommits(
			ghc.ctx, ghc.owner, ghc.repo, ghc.stackBase, ghc.HeadSHA(), nil,
		)
		if err != nil {
			return nil, errors.Wrap(err, "failed to compare stack base and pull request head")
		}
		if comparison == nil {
			return nil, errors.New("GitHub returned an empty stack comparison")
		}
		ghc.stackComparison = comparison
	}
	return ghc.stackComparison, nil
}

func (ghc *GitHubContext) ChangedFiles() ([]*File, error) {
	if ghc.files == nil {
		allFiles, err := ghc.loadChangedFiles()
		if err != nil {
			return nil, err
		}

		ghc.files = make([]*File, 0, len(allFiles))
		for _, f := range allFiles {
			status := FileModified
			switch f.GetStatus() {
			case "added":
				status = FileAdded
			case "removed":
				status = FileDeleted
			case "renamed":
				// Break renames into components: the new file is added and we
				// generate an extra entry for the old file that is deleted.
				// Attribute all modifications to the new file to avoid double
				// counting.
				status = FileAdded
				ghc.files = append(ghc.files, &File{
					Filename:  f.GetPreviousFilename(),
					Status:    FileDeleted,
					Additions: 0,
					Deletions: 0,
				})
			}

			ghc.files = append(ghc.files, &File{
				Filename:  f.GetFilename(),
				Status:    status,
				Additions: f.GetAdditions(),
				Deletions: f.GetDeletions(),
			})
		}
	}

	return ghc.files, nil
}

func (ghc *GitHubContext) loadChangedFiles() ([]*github.CommitFile, error) {
	if ghc.comparesStackTarget() {
		comparison, err := ghc.loadStackComparison()
		if err != nil {
			return nil, err
		}
		if comparison.Files == nil {
			return nil, errors.New("stack comparison did not include changed files")
		}
		// GitHub can truncate a comparison at 300 files. Require a complete
		// comparison before evaluating any rules that depend on changed files.
		if len(comparison.Files) >= 300 {
			return nil, errors.New("stack comparison reached GitHub's 300-file limit")
		}
		for _, file := range comparison.Files {
			if file.GetFilename() == "" || file.GetStatus() == "" || file.Additions == nil || file.Deletions == nil ||
				(file.GetStatus() == "renamed" && file.GetPreviousFilename() == "") {
				return nil, errors.New("stack comparison returned incomplete file metadata")
			}
		}
		return comparison.Files, nil
	}

	if count := ghc.pr.ChangedFiles; count > MaxPullRequestFiles {
		return nil, errors.Errorf("number of changed files (%d) exceeds limit (%d)", count, MaxPullRequestFiles)
	}
	opt := github.ListOptions{PerPage: 100}
	var allFiles []*github.CommitFile
	for {
		files, res, err := ghc.client.PullRequests.ListFiles(ghc.ctx, ghc.owner, ghc.repo, ghc.number, &opt)
		if err != nil {
			return nil, errors.Wrap(err, "failed to list pull request files")
		}
		allFiles = append(allFiles, files...)
		if res.NextPage == 0 {
			return allFiles, nil
		}
		opt.Page = res.NextPage
	}
}

func (ghc *GitHubContext) Commits() ([]*Commit, error) {
	if ghc.commits == nil {
		var err error
		if ghc.comparesStackTarget() {
			ghc.commits, err = ghc.loadStackCommits()
		} else {
			err = ghc.loadPagedData()
		}
		if err != nil {
			return nil, err
		}
	}
	if len(ghc.commits) >= MaxPullRequestCommits {
		return nil, errors.Errorf("too many commits in pull request, maximum is %d", MaxPullRequestCommits)
	}
	return ghc.commits, nil
}

// loadStackCommits resolves the comparison's immutable commits with the same
// author and signature metadata used for a standalone pull request.
func (ghc *GitHubContext) loadStackCommits() ([]*Commit, error) {
	comparison, err := ghc.loadStackComparison()
	if err != nil {
		return nil, err
	}
	if total := comparison.GetTotalCommits(); total != len(comparison.Commits) {
		return nil, errors.Errorf("stack comparison returned %d of %d commits", len(comparison.Commits), total)
	}
	if len(comparison.Commits) >= MaxPullRequestCommits {
		return nil, errors.Errorf("too many commits in stack comparison, maximum is %d", MaxPullRequestCommits-1)
	}
	ids := make([]githubv4.ID, 0, len(comparison.Commits))
	for _, commit := range comparison.Commits {
		if commit.GetNodeID() == "" || commit.GetSHA() == "" {
			return nil, errors.New("stack comparison returned a commit without a node ID or SHA")
		}
		ids = append(ids, githubv4.ID(commit.GetNodeID()))
	}

	commits := make([]*v4PullRequestCommit, 0, len(ids))
	for batch := range slices.Chunk(ids, 80) {
		var q struct {
			Nodes []struct {
				Commit v4Commit `graphql:"... on Commit"`
			} `graphql:"nodes(ids: $ids)"`
		}
		if err := ghc.v4client.Query(ghc.ctx, &q, map[string]any{"ids": batch}); err != nil {
			return nil, errors.Wrap(err, "failed to load stack commits")
		}
		if len(q.Nodes) != len(batch) {
			return nil, errors.New("GitHub did not return every commit in the stack comparison")
		}
		for _, node := range q.Nodes {
			if node.Commit.OID != comparison.Commits[len(commits)].GetSHA() {
				return nil, errors.New("GitHub returned a different commit from the stack comparison")
			}
			commits = append(commits, &v4PullRequestCommit{Commit: node.Commit})
		}
	}
	return ghc.processCommits(commits)
}

func (ghc *GitHubContext) PushedAt(sha string) (time.Time, error) {
	repoID := ghc.pr.BaseRepository.DatabaseID
	if ghc.pushedAt == nil {
		ghc.pushedAt = make(map[string]time.Time)
	}

	// This list contains the commits that may contain the push time. When
	// commits are pushed in a batch, only the head commit of the batch has a
	// recorded time in GitHub, but all commits in the batch share the same
	// timestamp. This list lets us cache the times for all of the commits in
	// the batch that we considered while looking for the head of the batch.
	candidateSHAs := []string{sha}

	var pushedAt time.Time
	var err error
	for {
		// Starting from the most recent SHA, search towards the head of the
		// pull request until we find a commit that's either already in the
		// cache or that has status checks. This commit is the head of the
		// batch containing the initial commit.
		sha := candidateSHAs[len(candidateSHAs)-1]

		pushedAt, err = ghc.tryPushedAt(repoID, sha)
		if err != nil {
			return time.Time{}, err
		}
		if !pushedAt.IsZero() {
			break
		}

		c, err := ghc.nextChildCommit(sha)
		if err != nil {
			return time.Time{}, err
		}
		if c == nil {
			break
		}
		candidateSHAs = append(candidateSHAs, c.SHA)
	}

	// After looking at all relevant commits, if we found no push time, default
	// to the evaluation timestamp (i.e. now)
	if pushedAt.IsZero() {
		pushedAt = ghc.EvaluationTimestamp()
	}

	for _, sha := range candidateSHAs {
		ghc.pushedAt[sha] = pushedAt
		if gc := ghc.globalCache; gc != nil {
			gc.SetPushedAt(repoID, sha, pushedAt)
		}
	}

	return pushedAt, nil
}

// tryPushedAt attempts to get the push time for a commit from the local cache,
// the global cache, or the GitHub API. It returns the zero time if it could
// not find a push time in any source.
//
// We prefer the local cache to the global cache because it helps when there is
// no global cache and avoids the possibility that the global cache evicts
// entries during the lifetime of the context.
//
// The local cache must be initialized before calling tryPushedAt.
func (ghc *GitHubContext) tryPushedAt(repoID int64, sha string) (time.Time, error) {
	if t, ok := ghc.pushedAt[sha]; ok {
		return t, nil
	}
	if gc := ghc.globalCache; gc != nil {
		if t, ok := gc.GetPushedAt(repoID, sha); ok {
			ghc.pushedAt[sha] = t
			return t, nil
		}
	}
	return ghc.loadPushedAt(sha)
}

// nextChildCommit returns the child commit for the given SHA or nil if the SHA
// is the head of the pull request. A child commit is a commit that has SHA as
// a parent.
func (ghc *GitHubContext) nextChildCommit(sha string) (*Commit, error) {
	if sha == ghc.HeadSHA() {
		// Optimization: exit early if asked about the head SHA
		return nil, nil
	}

	commits, err := ghc.Commits()
	if err != nil {
		return nil, err
	}

	for _, c := range commits {
		if slices.Contains(c.Parents, sha) {
			return c, nil
		}
	}
	return nil, nil
}

func (ghc *GitHubContext) Comments() ([]*Comment, error) {
	if ghc.comments == nil {
		if err := ghc.loadPagedData(); err != nil {
			return nil, err
		}
	}
	return ghc.comments, nil
}

func (ghc *GitHubContext) Reviews() ([]*Review, error) {
	if ghc.reviews == nil {
		if err := ghc.loadPagedData(); err != nil {
			return nil, err
		}
	}
	return ghc.reviews, nil
}

func (ghc *GitHubContext) RepositoryCollaborators(minPermission Permission) ([]*Collaborator, error) {
	if ghc.collaborators == nil {
		ghc.collaborators = make(map[Permission][]*Collaborator)
	}

	if cached, ok := ghc.collaborators[minPermission]; ok {
		return cached, nil
	}

	// For reviewer assignment, we need to figure out how each collaborator
	// gets permissions on the repository. We _should_ be able to do this
	// by examining the permission sources for each collaborator, but this
	// API is inaccurate as of 2021-05-06. Specifically:
	//
	//   - Organization permissions are not reported correctly
	//   - Triage/Maintain permissions are not supported
	//   - Organization owners have both org and repo sources
	//
	// But even if this API was correct, it is not available to GitHub App
	// integrations at this time.
	//
	// Instead, query for all collaborators and direct collaborators, then
	// join that information with team permissions and membership to
	// produce the final list of collaborators. This is expensive, but
	// should only be used when assigning user reviewers, in which case
	// almost all of the calls would have been made anyway.

	directPerms := make(map[string]Permission)
	directOpts := &github.ListCollaboratorsOptions{
		Affiliation: "direct",
		Permission:  minPermission.GitHubString(),
		PerPage:     100,
	}
	for {
		users, resp, err := ghc.client.Repositories.ListCollaborators(ghc.ctx, ghc.owner, ghc.repo, directOpts)
		if err != nil {
			return nil, errors.Wrap(err, "failed to load direct repository collaborators")
		}

		for _, u := range users {
			directPerms[u.GetLogin()] = ParseRepositoryPermissions(u.GetPermissions())
		}

		if resp.NextPage == 0 {
			break
		}
		directOpts.Page = resp.NextPage
	}

	var collaborators []*Collaborator
	allOpts := &github.ListCollaboratorsOptions{
		Affiliation: "all",
		Permission:  minPermission.GitHubString(),
		PerPage:     100,
	}
	for {
		users, resp, err := ghc.client.Repositories.ListCollaborators(ghc.ctx, ghc.owner, ghc.repo, allOpts)
		if err != nil {
			return nil, errors.Wrap(err, "failed to load all repository collaborators")
		}

		for _, u := range users {
			collaborators = append(collaborators, &Collaborator{
				Name: u.GetLogin(),
				Permissions: []CollaboratorPermission{
					{Permission: ParseRepositoryPermissions(u.GetPermissions())},
				},
			})
		}

		if resp.NextPage == 0 {
			break
		}
		allOpts.Page = resp.NextPage
	}

	teamPerms, err := ghc.Teams()
	if err != nil {
		return nil, err
	}

	teamMembership := make(map[string][]string)
	for team := range teamPerms {
		members, err := ghc.TeamMembers(ghc.owner + "/" + team)
		if err != nil {
			return nil, err
		}

		for _, member := range members {
			teamMembership[member] = append(teamMembership[member], team)
		}
	}

	fillPermissions := func(c *Collaborator) {
		overall := c.Permissions[0].Permission // from above, every collaborator has at least one permission

		if dp, ok := directPerms[c.Name]; ok {
			if dp >= overall {
				c.Permissions[0].ViaRepo = true
			} else if dp > PermissionNone {
				c.Permissions = append(c.Permissions, CollaboratorPermission{
					Permission: dp,
					ViaRepo:    true,
				})
			}
		}

		for _, team := range teamMembership[c.Name] {
			tp := teamPerms[team]
			if tp >= overall {
				c.Permissions[0].ViaRepo = true
			} else if tp > PermissionNone {
				c.Permissions = append(c.Permissions, CollaboratorPermission{
					Permission: tp,
					ViaRepo:    true,
				})
			}
		}
	}

	for _, c := range collaborators {
		fillPermissions(c)
	}

	ghc.collaborators[minPermission] = collaborators
	return ghc.collaborators[minPermission], nil
}

func (ghc *GitHubContext) CollaboratorPermission(user string) (Permission, error) {
	if ghc.permissions == nil {
		ghc.permissions = make(map[string]Permission)
	}
	if p, ok := ghc.permissions[user]; ok {
		return p, nil
	}

	// Use GraphQL because the v3 API to get collaborator permissions does not
	// support maintain and triage permissions as of 2021-05-07.
	var q struct {
		Repository struct {
			Collaborators struct {
				PageInfo v4PageInfo
				Edges    []struct {
					Permission string
				}
				Nodes []v4Actor
			} `graphql:"collaborators(query: $user, first: 100, after: $cursor)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	qvars := map[string]any{
		"owner":  githubv4.String(ghc.owner),
		"name":   githubv4.String(ghc.repo),
		"user":   githubv4.String(user),
		"cursor": (*githubv4.String)(nil),
	}

	// The "query" argument does substring matching, so we might need to
	// iterate through multiple users before we find the one we're looking for.
	var perm Permission
	for {
		if err := ghc.v4client.Query(ghc.ctx, &q, qvars); err != nil {
			return PermissionNone, errors.Wrap(err, "failed to get collaborator permission")
		}
		if idx := findUserIndex(user, q.Repository.Collaborators.Nodes); idx >= 0 {
			p, err := ParsePermission(q.Repository.Collaborators.Edges[idx].Permission)
			if err != nil {
				return PermissionNone, err
			}
			perm = p
			break
		}
		if !q.Repository.Collaborators.PageInfo.UpdateCursor(qvars, "cursor") {
			break
		}
	}

	ghc.permissions[user] = perm
	return perm, nil
}

func findUserIndex(user string, users []v4Actor) int {
	for i, u := range users {
		if u.GetV3Login() == user {
			return i
		}
	}
	return -1
}

func (ghc *GitHubContext) RequestedReviewers() ([]*Reviewer, error) {
	if ghc.reviewers == nil {
		if err := ghc.loadRequestedReviewers(); err != nil {
			return nil, err
		}
	}
	return ghc.reviewers, nil
}

func (ghc *GitHubContext) loadRequestedReviewers() error {
	var q struct {
		Repository struct {
			PullRequest struct {
				ReviewRequests struct {
					PageInfo v4PageInfo
					Nodes    []struct {
						RequestedReviewer v4RequestedReviewer
					}
				} `graphql:"reviewRequests(first: 100, after: $requestCursor)"`

				TimelineItems struct {
					PageInfo v4PageInfo
					Nodes    []struct {
						ReviewRequestRemovedEvent struct {
							Actor             v4Actor
							RequestedReviewer v4RequestedReviewer
						} `graphql:"... on ReviewRequestRemovedEvent"`
					}
				} `graphql:"timelineItems(first: 100, after: $timelineCursor, itemTypes: [REVIEW_REQUEST_REMOVED_EVENT])"`
			} `graphql:"pullRequest(number: $number)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	qvars := map[string]any{
		"owner":  githubv4.String(ghc.owner),
		"name":   githubv4.String(ghc.repo),
		"number": githubv4.Int(ghc.number),

		"requestCursor":  (*githubv4.String)(nil),
		"timelineCursor": (*githubv4.String)(nil),
	}

	reviewers := []*Reviewer{}
	for {
		complete := 0
		if err := ghc.v4client.Query(ghc.ctx, &q, qvars); err != nil {
			return errors.Wrap(err, "failed to load requested reviewers data")
		}

		for _, n := range q.Repository.PullRequest.ReviewRequests.Nodes {
			reviewers = append(reviewers, n.RequestedReviewer.ToReviewer(false))
		}
		if !q.Repository.PullRequest.ReviewRequests.PageInfo.UpdateCursor(qvars, "reviewCursor") {
			complete++
		}

		for _, n := range q.Repository.PullRequest.TimelineItems.Nodes {
			reviewers = append(reviewers, n.ReviewRequestRemovedEvent.RequestedReviewer.ToReviewer(true))
		}
		if !q.Repository.PullRequest.TimelineItems.PageInfo.UpdateCursor(qvars, "timelineCursor") {
			complete++
		}

		if complete == 2 {
			break
		}
	}
	ghc.reviewers = reviewers
	return nil
}

func (ghc *GitHubContext) Teams() (map[string]Permission, error) {
	if ghc.teams == nil {
		opt := &github.ListOptions{
			PerPage: 100,
		}

		allTeams := make(map[string]Permission)
		for {
			teams, resp, err := listTeams(ghc.ctx, ghc.client, ghc.owner, ghc.repo, opt)
			if err != nil {
				return nil, errors.Wrapf(err, "failed to list teams page %d", opt.Page)
			}
			for _, t := range teams {
				allTeams[t.GetSlug()] = ParsePermissionMap(t.Permissions)
			}
			if resp.NextPage == 0 {
				break
			}
			opt.Page = resp.NextPage
		}
		ghc.teams = allTeams
	}
	return ghc.teams, nil
}

func (ghc *GitHubContext) LatestStatuses() (map[string]string, error) {
	if ghc.statuses == nil {
		statuses, err := ghc.getStatuses()
		if err != nil {
			return nil, err
		}

		checkStatuses, err := ghc.getCheckStatuses()
		if err != nil {
			return nil, err
		}

		maps.Copy(statuses, checkStatuses)

		ghc.statuses = statuses
	}

	return ghc.statuses, nil
}

func (ghc *GitHubContext) getStatuses() (map[string]string, error) {
	opt := &github.ListOptions{
		PerPage: 100,
	}
	// get all pages of results
	statuses := make(map[string]string)
	for {
		combinedStatus, resp, err := ghc.client.Repositories.GetCombinedStatus(ghc.ctx, ghc.owner, ghc.repo, ghc.HeadSHA(), opt)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get statuses for page %d", opt.Page)
		}
		for _, s := range combinedStatus.Statuses {
			statuses[s.GetContext()] = s.GetState()
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return statuses, nil
}

func (ghc *GitHubContext) getCheckStatuses() (map[string]string, error) {
	opt := &github.ListCheckRunsOptions{
		PerPage: 100,
	}
	// get all pages of results
	statuses := make(map[string]string)
	for {
		checkRuns, resp, err := ghc.client.Checks.ListCheckRunsForRef(ghc.ctx, ghc.owner, ghc.repo, ghc.HeadSHA(), opt)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get check runs for page %d", opt.Page)
		}

		// Check runs are ordered from most to least recent. In some cases,
		// like when a commit is included in multiple PRs or when users re-run
		// checks, there may be multiple runs with the same name. We only want
		// to keep the first (most recent) result for each name.
		for _, checkRun := range checkRuns.CheckRuns {
			name := checkRun.GetName()
			if _, exists := statuses[name]; !exists {
				statuses[name] = checkRun.GetConclusion()
			}
		}

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return statuses, nil
}

func (ghc *GitHubContext) LatestWorkflowRuns() (map[string][]string, error) {
	if ghc.workflowRuns != nil {
		return ghc.workflowRuns, nil
	}

	opt := &github.ListWorkflowRunsOptions{
		ExcludePullRequests: true,
		HeadSHA:             ghc.HeadSHA(),
		PerPage:             100,
		Page:                0,
	}

	// The same workflow file can be triggered multiple times. For example:
	//
	// on:
	//  pull_request:
	//    types:
	//      - opened
	//      - synchronize
	//      - edited
	//  push:
	//
	// Within a single event type, we will take the latest result. For example,
	// for a `pull_request` event:
	//
	// If the workflow passes for the `opened` event, yet fails for `edited`
	// then we would consider the workflow passed initially, and then failed if
	// the user makes an edit to the PR that causes the workflow to run and fail.
	// This is because the failure came later and it's what GitHub will show on
	// the UI as the result of this workflow.
	//
	// If a workflow is triggered by multiple event types (`pull_request` and
	// `push` in the above example), we will apply the same logic to each event
	// type separately. Effectively this means that each one of the types, if
	// triggered, will have to match the policy separately. Assuming allowed
	// conclusions of `success`, here this would mean that both the
	// `pull_request` and `push` events would have to pass, if triggered, for
	// the workflow to be considered successful.
	runsWithDate := make(map[string]map[string]*github.WorkflowRun)
	for {
		runs, resp, err := ghc.client.Actions.ListRepositoryWorkflowRuns(ghc.ctx, ghc.owner, ghc.repo, opt)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get workflow runs for page %d", opt.Page)
		}

		for _, run := range runs.WorkflowRuns {
			if run.GetStatus() != "completed" {
				continue
			}

			eventName := run.GetEvent()

			previousRuns := runsWithDate[*run.Path]
			if previousRuns == nil {
				previousRuns = make(map[string]*github.WorkflowRun)
				runsWithDate[*run.Path] = previousRuns
			}

			previousRun := previousRuns[eventName]

			// This is an older run than one we've already saw, so ignore it.
			if previousRun != nil && run.GetUpdatedAt().Before(previousRun.GetUpdatedAt().Time) {
				continue
			}

			previousRuns[eventName] = run
		}

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	ghc.workflowRuns = make(map[string][]string, len(runsWithDate))
	for path, eventRuns := range runsWithDate {
		for _, run := range eventRuns {
			ghc.workflowRuns[path] = append(ghc.workflowRuns[path], run.GetConclusion())
		}
	}
	return ghc.workflowRuns, nil
}

func (ghc *GitHubContext) Labels() ([]string, error) {
	if ghc.labels == nil {
		issueLabels, _, err := ghc.client.Issues.ListLabelsByIssue(ghc.ctx, ghc.owner, ghc.repo, ghc.number, &github.ListOptions{
			Page:    0,
			PerPage: 100,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list labels")
		}

		labels := make([]string, len(issueLabels))
		for i, label := range issueLabels {
			labels[i] = strings.ToLower(label.GetName())
		}
		ghc.labels = labels
	}
	return ghc.labels, nil
}

func (ghc *GitHubContext) loadPagedData() error {
	// This query is tuned to use a single GraphQL rate limit point per
	// execution. For most PRs, this means loading all commits, comments, and
	// reviews in one request with the minimal possible cost.
	//
	// Before adjusting any of the page sizes or returned properties, verify
	// that the query cost does not increase. For example, setting all of the
	// page sizes to 100 increases the query cost to 2 as of 2025-11-25.
	type page struct {
		Repository struct {
			PullRequest struct {
				HeadRefOID string `graphql:"headRefOid @skip(if: $includeCommits)"`
				Commits    struct {
					PageInfo v4PageInfo
					Nodes    []*v4PullRequestCommit
				} `graphql:"commits(first: 80, after: $commitCursor) @include(if: $includeCommits)"`

				Comments struct {
					PageInfo v4PageInfo
					Nodes    []v4IssueComment
				} `graphql:"comments(first: 100, after: $commentCursor)"`

				Reviews struct {
					PageInfo v4PageInfo
					Nodes    []v4PullRequestReview
				} `graphql:"reviews(first: 50, after: $reviewCursor, states: [APPROVED, CHANGES_REQUESTED, COMMENTED])"`
			} `graphql:"pullRequest(number: $number)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	compareStack := ghc.comparesStackTarget()
	qvars := map[string]any{
		"owner":  githubv4.String(ghc.owner),
		"name":   githubv4.String(ghc.repo),
		"number": githubv4.Int(ghc.number),

		"commitCursor":   (*githubv4.String)(nil),
		"includeCommits": githubv4.Boolean(!compareStack),
		"commentCursor":  (*githubv4.String)(nil),
		"reviewCursor":   (*githubv4.String)(nil),
	}

	rawCommits := []*v4PullRequestCommit{}
	comments := []*Comment{}
	reviews := []*Review{}

	for {
		complete := 0
		var q page
		if err := ghc.v4client.Query(ghc.ctx, &q, qvars); err != nil {
			return errors.Wrap(err, "failed to load pull request data")
		}

		// Stack commits come from a separate comparison pinned to the original
		// head. Check each page before mixing its feedback with those commits.
		if head := q.Repository.PullRequest.HeadRefOID; compareStack && head != ghc.HeadSHA() {
			return errors.Errorf("pull request head changed while loading comments and reviews: expected %.10s, got %.10s", ghc.HeadSHA(), head)
		}

		rawCommits = append(rawCommits, q.Repository.PullRequest.Commits.Nodes...)
		if !q.Repository.PullRequest.Commits.PageInfo.UpdateCursor(qvars, "commitCursor") {
			complete++
		}

		for _, c := range q.Repository.PullRequest.Comments.Nodes {
			comments = append(comments, c.ToComment())
		}
		if !q.Repository.PullRequest.Comments.PageInfo.UpdateCursor(qvars, "commentCursor") {
			complete++
		}

		for _, r := range q.Repository.PullRequest.Reviews.Nodes {
			switch r.State {
			case "COMMENTED":
				comments = append(comments, r.ToComment())
				fallthrough
			case "APPROVED", "CHANGES_REQUESTED":
				reviews = append(reviews, r.ToReview())
			}
		}
		if !q.Repository.PullRequest.Reviews.PageInfo.UpdateCursor(qvars, "reviewCursor") {
			complete++
		}

		if complete == 3 {
			break
		}
	}

	ghc.comments = comments
	ghc.reviews = reviews

	if !compareStack {
		var err error
		ghc.commits, err = ghc.processCommits(rawCommits)
		if err != nil {
			return errors.Wrap(err, "failed to process commits")
		}
	}

	return nil
}

func (ghc *GitHubContext) processCommits(rawCommits []*v4PullRequestCommit) ([]*Commit, error) {
	commits := make([]*Commit, 0, len(rawCommits))
	foundHead := false

	for _, r := range rawCommits {
		c := r.Commit.ToCommit()
		if c.SHA == ghc.pr.HeadRefOID {
			foundHead = true
		}
		commits = append(commits, c)
	}

	// fail early if head is missing from the pull request
	if !foundHead {
		return nil, errors.Errorf("head commit %.10s is missing, probably due to a force-push", ghc.pr.HeadRefOID)
	}

	return commits, nil
}

func (ghc *GitHubContext) loadPushedAt(sha string) (time.Time, error) {
	opt := &github.ListOptions{
		PerPage: 100,
	}

	// ListStatuses returns statuses in reverse chronological order, so the
	// last item on the last page is the oldest status, which must have been
	// posted after someone pushed the commit.
	for {
		statuses, resp, err := ghc.client.Repositories.ListStatuses(ghc.ctx, ghc.owner, ghc.repo, sha, opt)
		if err != nil {
			return time.Time{}, errors.Wrapf(err, "failed to list statuses for page %d", opt.Page)
		}
		if len(statuses) == 0 {
			return time.Time{}, nil
		}
		if resp.NextPage == 0 {
			last := statuses[len(statuses)-1]
			return last.GetCreatedAt().Time, nil
		}
		opt.Page = resp.NextPage
	}
}

// if adding new fields to this struct, modify Locator#toV4() and Locator#IsComplete() as well
type v4PullRequest struct {
	Author    v4Actor
	Title     string
	CreatedAt time.Time
	State     string

	IsCrossRepository bool
	IsDraft           bool

	HeadRefOID     string
	HeadRefName    string
	HeadRepository struct {
		Name  string
		Owner v4Actor
	}

	BaseRefName    string
	BaseRepository struct {
		DatabaseID int64
	}

	ChangedFiles int
}

type v4PageInfo struct {
	EndCursor   *githubv4.String
	HasNextPage bool
}

// UpdateCursor modifies the named cursor value in the the query variable map
// and returns true if there are additional pages.
func (pi v4PageInfo) UpdateCursor(vars map[string]any, name string) bool {
	if pi.HasNextPage && pi.EndCursor != nil {
		vars[name] = new(*pi.EndCursor)
		return true
	}

	// if this was the last page, set cursor so the next response is empty
	// on all queuries after that, the end cursor will be nil
	if pi.EndCursor != nil {
		vars[name] = new(*pi.EndCursor)
	}
	return false
}

type v4PullRequestReview struct {
	ID           string
	Author       v4Actor
	State        string
	Body         string
	SubmittedAt  time.Time
	LastEditedAt time.Time

	Commit struct {
		OID string
	}

	// GitHub currently allows at most 15 review requests, so any review could
	// not be on behalf of more than 15 teams.
	OnBehalfOf struct {
		Nodes []struct {
			Slug string
		}
	} `graphql:"onBehalfOf(first: 15)"`
}

func (r *v4PullRequestReview) ToReview() *Review {
	teams := make([]string, len(r.OnBehalfOf.Nodes))
	for i, n := range r.OnBehalfOf.Nodes {
		teams[i] = n.Slug
	}

	return &Review{
		ID:           r.ID,
		CreatedAt:    r.SubmittedAt,
		LastEditedAt: r.LastEditedAt,
		Author:       r.Author.GetV3Login(),
		State:        ReviewState(strings.ToLower(r.State)),
		Body:         r.Body,
		SHA:          r.Commit.OID,
		Teams:        teams,
	}
}

func (r *v4PullRequestReview) ToComment() *Comment {
	return &Comment{
		CreatedAt:    r.SubmittedAt,
		LastEditedAt: r.LastEditedAt,
		Author:       r.Author.GetV3Login(),
		Body:         r.Body,
	}
}

type v4IssueComment struct {
	Author       v4Actor
	Body         string
	CreatedAt    time.Time
	LastEditedAt time.Time
}

func (c *v4IssueComment) ToComment() *Comment {
	return &Comment{
		CreatedAt:    c.CreatedAt,
		LastEditedAt: c.LastEditedAt,
		Author:       c.Author.GetV3Login(),
		Body:         c.Body,
	}
}

type v4PullRequestCommit struct {
	Commit v4Commit
}

type v4Commit struct {
	OID             string
	Author          v4GitActor
	Committer       v4GitActor
	CommittedViaWeb bool
	Parents         struct {
		Nodes []struct {
			OID string
		}
	} `graphql:"parents(first: 3)"`
	Signature *v4GitSignature
}

func (c *v4Commit) ToCommit() *Commit {
	var parents []string
	for _, p := range c.Parents.Nodes {
		parents = append(parents, p.OID)
	}

	var signature *Signature
	if c.Signature != nil {
		signature = c.Signature.ToSignature()
	}

	return &Commit{
		SHA:             c.OID,
		Parents:         parents,
		CommittedViaWeb: c.CommittedViaWeb,
		Author:          c.Author.User.GetV3Login(),
		Committer:       c.Committer.User.GetV3Login(),
		Signature:       signature,
	}
}

type v4RequestedReviewer struct {
	User v4Actor `graphql:"... on User"`
	Team v4Team  `graphql:"... on Team"`
}

func (rr *v4RequestedReviewer) ToReviewer(removed bool) *Reviewer {
	r := Reviewer{
		Removed: removed,
	}
	switch {
	case rr.User.Login != "":
		r.Type = ReviewerUser
		r.Name = rr.User.GetV3Login()
	case rr.Team.Slug != "":
		r.Type = ReviewerTeam
		r.Name = rr.Team.Slug
	}
	return &r
}

type v4Team struct {
	Slug string
}

type v4Actor struct {
	Type  string `graphql:"__typename"`
	Login string
}

// GetV3Login returns a V3-compatible login string. These login strings contain
// the "[bot]" suffix for GitHub identities.
func (a *v4Actor) GetV3Login() string {
	if a == nil {
		return ""
	}
	if a.Type == "Bot" {
		return a.Login + "[bot]"
	}
	return a.Login
}

type v4GitActor struct {
	User *v4Actor
}

func isNotFound(err error) bool {
	if rerr, ok := err.(*github.ErrorResponse); ok {
		return rerr.Response.StatusCode == http.StatusNotFound
	}
	return false
}

type v4GitSignature struct {
	Type  string           `graphql:"__typename"`
	GPG   v4GpgSignature   `graphql:"... on GpgSignature"`
	SMIME v4SmimeSignature `graphql:"... on SmimeSignature"`
	SSH   v4SshSignature   `graphql:"... on SshSignature"`
}

func (s *v4GitSignature) ToSignature() *Signature {
	switch SignatureType(s.Type) {
	case SignatureGpg:
		return &Signature{
			IsValid: s.GPG.IsValid,
			KeyID:   s.GPG.KeyID,
			Signer:  s.GPG.Signer.GetV3Login(),
			State:   s.GPG.State,
			Type:    SignatureGpg,
		}
	case SignatureSmime:
		return &Signature{
			IsValid: s.SMIME.IsValid,
			Signer:  s.SMIME.Signer.GetV3Login(),
			State:   s.SMIME.State,
			Type:    SignatureSmime,
		}
	case SignatureSSH:
		return &Signature{
			IsValid:        s.SSH.IsValid,
			KeyFingerprint: s.SSH.KeyFingerprint,
			Signer:         s.SSH.Signer.GetV3Login(),
			State:          s.SSH.State,
			Type:           SignatureSSH,
		}
	default:
		return nil
	}
}

type v4SmimeSignature struct {
	Email             string
	IsValid           bool
	Payload           string
	Signature         string
	Signer            *v4Actor
	State             string
	WasSignedByGitHub bool
}

type v4GpgSignature struct {
	Email             string
	IsValid           bool
	KeyID             string
	Payload           string
	Signature         string
	Signer            *v4Actor
	State             string
	WasSignedByGitHub bool
}

type v4SshSignature struct {
	Email             string
	IsValid           bool
	KeyFingerprint    string
	Payload           string
	Signature         string
	Signer            *v4Actor
	State             string
	WasSignedByGitHub bool
}
