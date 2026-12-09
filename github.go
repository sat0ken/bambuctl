//go:build serve

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// githubClient talks to GitHub's OAuth web flow and REST API. Its URLs
// are fields so tests can point it at a fake.
type githubClient struct {
	ClientID, ClientSecret string
	WebURL                 string // https://github.com
	APIURL                 string // https://api.github.com
	HTTP                   *http.Client
}

func newGitHubClient(id, secret string) *githubClient {
	return &githubClient{
		ClientID: id, ClientSecret: secret,
		WebURL: "https://github.com", APIURL: "https://api.github.com",
		HTTP: &http.Client{Timeout: 20 * time.Second},
	}
}

// authorizeURL is where a browser goes to log in. No scope: the login
// reads only public information.
func (g *githubClient) authorizeURL(redirect, state string) string {
	v := url.Values{"client_id": {g.ClientID}, "redirect_uri": {redirect}, "state": {state}, "allow_signup": {"false"}}
	return g.WebURL + "/login/oauth/authorize?" + v.Encode()
}

// exchange turns the code GitHub sent back into a token.
func (g *githubClient) exchange(ctx context.Context, code, redirect string) (string, error) {
	form := url.Values{"client_id": {g.ClientID}, "client_secret": {g.ClientSecret}, "code": {code}, "redirect_uri": {redirect}}
	req, err := http.NewRequestWithContext(ctx, "POST", g.WebURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var res struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := g.do(req, &res); err != nil {
		return "", err
	}
	if res.AccessToken == "" {
		return "", fmt.Errorf("GitHub がトークンを返しませんでした: %s %s", res.Error, res.Description)
	}
	return res.AccessToken, nil
}

func (g *githubClient) do(req *http.Request, v any) error {
	req.Header.Set("User-Agent", "bambuctl")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return errGitHubNotFound
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		json.Unmarshal(body, &e)
		return fmt.Errorf("GitHub が %s を返しました: %s", resp.Status, e.Message)
	}
	return json.Unmarshal(body, v)
}

var errGitHubNotFound = errors.New("GitHub に見つかりません")

func (g *githubClient) get(ctx context.Context, token, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", g.APIURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return g.do(req, v)
}

// user returns the login of the token's user.
func (g *githubClient) user(ctx context.Context, token string) (string, error) {
	var u struct {
		Login string `json:"login"`
	}
	if err := g.get(ctx, token, "/user", &u); err != nil {
		return "", err
	}
	if u.Login == "" {
		return "", errors.New("GitHub がユーザー名を返しませんでした")
	}
	return u.Login, nil
}

// ghRepo is a repository as the API describes it.
type ghRepo struct {
	FullName      string    `json:"full_name"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Private       bool      `json:"private"`
	CloneURL      string    `json:"clone_url"`
	HTMLURL       string    `json:"html_url"`
	DefaultBranch string    `json:"default_branch"`
	PushedAt      time.Time `json:"pushed_at"`
}

// repos lists the user's own public repositories, latest push first.
func (g *githubClient) repos(ctx context.Context, token string) ([]ghRepo, error) {
	var all []ghRepo
	for page := 1; page <= 5; page++ {
		var rs []ghRepo
		path := fmt.Sprintf("/user/repos?type=owner&sort=pushed&per_page=100&page=%d", page)
		if err := g.get(ctx, token, path, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			if !r.Private {
				all = append(all, r)
			}
		}
		if len(rs) < 100 {
			break
		}
	}
	return all, nil
}

// repo describes owner/name.
func (g *githubClient) repo(ctx context.Context, token, fullName string) (ghRepo, error) {
	var r ghRepo
	err := g.get(ctx, token, "/repos/"+fullName, &r)
	return r, err
}

// branches lists a repository's branches.
func (g *githubClient) branches(ctx context.Context, token, fullName string) ([]string, error) {
	var names []string
	for page := 1; page <= 5; page++ {
		var bs []struct {
			Name string `json:"name"`
		}
		if err := g.get(ctx, token, fmt.Sprintf("/repos/%s/branches?per_page=100&page=%d", fullName, page), &bs); err != nil {
			return nil, err
		}
		for _, b := range bs {
			names = append(names, b.Name)
		}
		if len(bs) < 100 {
			break
		}
	}
	return names, nil
}

var ghNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

// repoName reads "owner/name" from what a person typed: the name itself
// or a github.com URL.
func repoName(s string) (string, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "github.com/")
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 || !ghNameRe.MatchString(parts[0]) || !ghNameRe.MatchString(parts[1]) {
		return "", fmt.Errorf("リポジトリ %q がわかりません。owner/name か https://github.com/owner/name の形で入れてください", s)
	}
	return parts[0] + "/" + parts[1], nil
}
