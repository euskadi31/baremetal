package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Visibility of a repository.
type Visibility int

// Repository visibilities. Unknown is returned when it cannot be determined.
const (
	VisibilityUnknown Visibility = iota
	VisibilityPublic
	VisibilityPrivate
)

// RepoVisibility reports whether owner/repo is public. It needs a token that
// can read the repository (a PAT). apiBase defaults to https://api.github.com.
func RepoVisibility(ctx context.Context, hc *http.Client, apiBase, token, owner, repo string) (Visibility, error) {
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}

	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/%s", apiBase, owner, repo), nil)
	if err != nil {
		return VisibilityUnknown, err
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := hc.Do(req)
	if err != nil {
		return VisibilityUnknown, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return VisibilityUnknown, ErrAuth
	case http.StatusNotFound:
		return VisibilityUnknown, fmt.Errorf("%w: repository %s/%s (or the token cannot see it)", ErrNotFound, owner, repo)
	default:
		return VisibilityUnknown, fmt.Errorf("unexpected status %s", resp.Status)
	}

	var body struct {
		Private *bool `json:"private"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return VisibilityUnknown, err
	}

	if body.Private == nil {
		return VisibilityUnknown, errors.New("response did not include repository visibility")
	}

	if *body.Private {
		return VisibilityPrivate, nil
	}

	return VisibilityPublic, nil
}
