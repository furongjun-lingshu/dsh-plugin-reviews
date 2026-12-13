package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type githubLogin struct{ client *http.Client }

var (
	errDenied   = errors.New("GitHub rejected the credentials")
	errProvider = errors.New("GitHub unavailable or invalid response")
)

func (g githubLogin) fetch(req *http.Request, dest any) error {
	req.Header.Set("User-Agent", "dsh-plugin-review")
	resp, err := g.client.Do(req)
	if err != nil {
		return errProvider
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errDenied
	}
	if resp.StatusCode != http.StatusOK {
		return errProvider
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, dest) != nil {
		return errProvider
	}
	return nil
}

func (g githubLogin) exchange(ctx context.Context, cfg config, code, verifier string) (identity, error) {
	body, err := json.Marshal(map[string]string{"client_id": cfg.id, "client_secret": cfg.secret, "redirect_uri": cfg.redirect,
		"code": code, "code_verifier": verifier})
	if err != nil {
		return identity{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", bytes.NewReader(body))
	if err != nil {
		return identity{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	var result struct {
		Token string `json:"access_token"`
		Error string `json:"error"`
	}
	if err = g.fetch(req, &result); err != nil {
		return identity{}, err
	}
	if result.Error != "" {
		return identity{}, errDenied
	}
	if strings.TrimSpace(result.Token) == "" {
		return identity{}, errProvider
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return identity{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+result.Token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	var profile struct {
		ID     json.Number `json:"id"`
		Login  string      `json:"login"`
		Name   string      `json:"name"`
		Avatar *string     `json:"avatar_url"`
		URL    string      `json:"html_url"`
	}
	if err = g.fetch(req, &profile); err != nil {
		return identity{}, err
	}
	id, err := strconv.ParseUint(profile.ID.String(), 10, 64)
	if err != nil || id == 0 {
		return identity{}, errProvider
	}
	user := identity{id: strconv.FormatUint(id, 10), login: strings.TrimSpace(profile.Login), name: profile.Name, avatar: profile.Avatar, profile: profile.URL}
	if user.login == "" {
		user.login = "gh-" + user.id
	}
	if user.profile == "" {
		user.profile = "https://github.com/" + url.PathEscape(user.login)
	}
	return user, nil
}
