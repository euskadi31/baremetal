package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Scope is the GitHub registration scope.
type Scope string

// Registration scopes.
const (
	ScopeRepository   Scope = "repository"
	ScopeOrganization Scope = "organization"
)

// Target is a parsed GitHub registration URL.
type Target struct {
	URL   string // normalized registration URL
	Host  string
	Owner string
	Repo  string // empty for organization scope
	Scope Scope
}

// Slug returns "owner/repo" or "owner".
func (t Target) Slug() string {
	if t.Repo == "" {
		return t.Owner
	}

	return t.Owner + "/" + t.Repo
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// ParseGitHubURL parses https://github.com/<owner>[/<repo>]. Only GitHub.com
// is supported in this version. A repository URL yields repository scope so
// that organization-wide runners are never registered unexpectedly.
func ParseGitHubURL(raw string) (Target, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return Target{}, fmt.Errorf("github url %q must look like https://github.com/<owner>[/<repo>]", raw)
	}

	if !strings.EqualFold(u.Host, "github.com") {
		return Target{}, fmt.Errorf("github host %q is not supported yet: only github.com is supported in this version", u.Host)
	}

	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Target{}, fmt.Errorf("github url %q must not contain credentials, query or fragment", raw)
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
	case len(parts) == 2:
	default:
		return Target{}, fmt.Errorf("github url %q must be https://github.com/<owner> or https://github.com/<owner>/<repo>", raw)
	}

	t := Target{Host: "github.com", Owner: parts[0], Scope: ScopeOrganization}
	if !nameRe.MatchString(t.Owner) {
		return Target{}, fmt.Errorf("github owner %q contains invalid characters", t.Owner)
	}

	if len(parts) == 2 {
		t.Repo = strings.TrimSuffix(parts[1], ".git")
		if !nameRe.MatchString(t.Repo) || t.Repo == "." || t.Repo == ".." {
			return Target{}, fmt.Errorf("github repository %q contains invalid characters", parts[1])
		}

		t.Scope = ScopeRepository
	}

	t.URL = "https://github.com/" + t.Slug()

	return t, nil
}
