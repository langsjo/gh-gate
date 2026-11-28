package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type github struct {
	api       string
	uploads   string
	tokenFile string
	hc        *http.Client
	onExpiry  func(time.Time)
}

// apiError is a response from GitHub refusing a call. Any other error from a
// write means the outcome is unknown.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub returned %d: %s", e.Status, e.Message)
}

func (g *github) token() (string, error) {
	b, err := os.ReadFile(g.tokenFile)
	if err != nil {
		return "", fmt.Errorf("read token: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", errors.New("token file is empty")
	}
	return t, nil
}

func (g *github) graphqlURL() string {
	if base, ok := strings.CutSuffix(g.api, "/api/v3"); ok {
		return base + "/api/graphql"
	}
	return g.api + "/graphql"
}

func (g *github) send(ctx context.Context, method, rawURL, contentType string, body io.Reader, size int64, out any) error {
	tok, err := g.token()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if exp := resp.Header.Get("github-authentication-token-expiration"); exp != "" && g.onExpiry != nil {
		for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
			if t, err := time.Parse(layout, exp); err == nil {
				g.onExpiry(t)
				break
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
			Errors  []struct {
				Message string `json:"message"`
				Code    string `json:"code"`
				Field   string `json:"field"`
			} `json:"errors"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			msg = e.Message
			for _, d := range e.Errors {
				msg += "; " + firstNonEmpty(d.Message, strings.TrimSpace(d.Field+" "+d.Code))
			}
		}
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
		return &apiError{Status: resp.StatusCode, Message: msg}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode GitHub response: %w", err)
		}
	}
	return nil
}

func (g *github) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	size := int64(-1)
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, size, ct = bytes.NewReader(b), int64(len(b)), "application/json"
	}
	return g.send(ctx, method, g.api+path, ct, body, size, out)
}

type ghRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

func (g *github) repoByName(ctx context.Context, fullName string) (*ghRepo, error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	var r ghRepo
	if err := g.do(ctx, "GET", "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func repoPath(id int64, rest string) string { return fmt.Sprintf("/repositories/%d%s", id, rest) }

func escapeRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func (g *github) branchSHA(ctx context.Context, repoID int64, branch string) (string, error) {
	var b struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := g.do(ctx, "GET", repoPath(repoID, "/branches/"+escapeRef(branch)), nil, &b); err != nil {
		return "", err
	}
	return b.Commit.SHA, nil
}

type ghPull struct {
	Number  int    `json:"number"`
	NodeID  string `json:"node_id"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Merged  bool   `json:"merged"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
}

func (g *github) pull(ctx context.Context, repoID int64, n int) (*ghPull, error) {
	var p ghPull
	if err := g.do(ctx, "GET", repoPath(repoID, fmt.Sprintf("/pulls/%d", n)), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

type ghIssue struct {
	Number      int             `json:"number"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	HTMLURL     string          `json:"html_url"`
	PullRequest json.RawMessage `json:"pull_request"`
}

func (g *github) issue(ctx context.Context, repoID int64, n int) (*ghIssue, error) {
	var i ghIssue
	if err := g.do(ctx, "GET", repoPath(repoID, fmt.Sprintf("/issues/%d", n)), nil, &i); err != nil {
		return nil, err
	}
	return &i, nil
}

func (g *github) graphql(ctx context.Context, query string, vars map[string]any) error {
	b, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := g.send(ctx, "POST", g.graphqlURL(), "application/json", bytes.NewReader(b), int64(len(b)), &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		msgs := make([]string, len(out.Errors))
		for i, e := range out.Errors {
			msgs[i] = e.Message
		}
		return &apiError{Status: 200, Message: strings.Join(msgs, "; ")}
	}
	return nil
}

// uploadAsset uploads an attachment the way `gh --attach` does and returns the
// asset URL.
func (g *github) uploadAsset(ctx context.Context, repoID int64, name, contentType string, data []byte) (string, error) {
	q := url.Values{}
	q.Set("name", name)
	q.Set("content_type", contentType)
	q.Set("repository_id", fmt.Sprint(repoID))
	var out struct {
		URL string `json:"url"`
	}
	if err := g.send(ctx, "POST", g.uploads+"/user-attachments/assets?"+q.Encode(), "application/octet-stream", bytes.NewReader(data), int64(len(data)), &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", errors.New("upload returned no asset URL")
	}
	return out.URL, nil
}

// gitAuthEnv returns environment variables that authenticate git's HTTPS
// requests with the token without writing it to any config file.
func (g *github) gitAuthEnv() ([]string, error) {
	tok, err := g.token()
	if err != nil {
		return nil, err
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	return []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic,
		"GIT_CONFIG_KEY_1=credential.helper",
		"GIT_CONFIG_VALUE_1=",
	}, nil
}
