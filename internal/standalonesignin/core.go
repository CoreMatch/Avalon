package standalonesignin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

var ErrRefused = errors.New("account credentials or link refused")

var accountID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type coreClient struct {
	base, clientID, secret string
	http                   *http.Client
	mu                     sync.Mutex
	token                  string
	expires                time.Time
}

func newCoreClient(base, id, secret string) (*coreClient, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) ||
		strings.TrimSpace(id) == "" || strings.TrimSpace(secret) == "" {
		return nil, errors.New("standalone sign-in requires a trusted Core URL and service credentials")
	}
	return &coreClient{
		base: strings.TrimRight(base, "/"), clientID: id, secret: secret,
		http: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func (c *coreClient) getToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(c.expires) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.clientID}, "client_secret": {c.secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		Token   string `json:"access_token"`
		Expires int    `json:"expires_in"`
	}
	status, err := c.do(req, &token)
	if err != nil || status != http.StatusOK || token.Token == "" || token.Expires <= 0 {
		return "", errors.New("Core service authorization unavailable")
	}
	c.token, c.expires = token.Token, time.Now().Add(time.Duration(min(token.Expires, 3600))*time.Second/2)
	return c.token, nil
}

func (c *coreClient) post(ctx context.Context, path string, body map[string]string, result any) (int, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return 0, err
	}
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return c.do(req, result)
}

func (c *coreClient) do(req *http.Request, result any) (int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, errors.New("Core request unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32769))
	if err != nil || len(body) > 32768 || json.Unmarshal(body, result) != nil {
		return resp.StatusCode, errors.New("invalid Core response")
	}
	return resp.StatusCode, nil
}

func (c *coreClient) verify(ctx context.Context, identifier, password string) (string, error) {
	var identity struct {
		UUID string `json:"uuid"`
	}
	status, err := c.post(ctx, "/internal/verify-credentials", map[string]string{"identifier": identifier, "password": password}, &identity)
	if err == nil && status == http.StatusUnauthorized {
		return "", ErrRefused
	}
	if err != nil || status != http.StatusOK || !accountID.MatchString(identity.UUID) {
		return "", errors.New("Core credential verification unavailable")
	}
	return identity.UUID, nil
}

func (c *coreClient) claim(ctx context.Context, email, name, password string) (string, error) {
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			UUID    string `json:"uuid"`
			Created *bool  `json:"created"`
		} `json:"data"`
	}
	status, err := c.post(ctx, "/internal/claim-user", map[string]string{"email": email, "username": name, "password": password}, &result)
	if err == nil && (status == http.StatusBadRequest || status == http.StatusConflict) {
		return "", ErrRefused
	}
	if err != nil || status != http.StatusOK || !result.Success || !accountID.MatchString(result.Data.UUID) || result.Data.Created == nil {
		return "", errors.New("Core claim unavailable")
	}
	if !*result.Data.Created {
		// Core can return an existing username/email without checking its password.
		existing, err := c.verify(ctx, email, password)
		if err != nil {
			return "", err
		}
		if existing != result.Data.UUID {
			return "", ErrRefused
		}
	}
	return result.Data.UUID, nil
}

func (c *coreClient) active(ctx context.Context, id string) (bool, error) {
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			Active *bool `json:"active"`
		} `json:"data"`
	}
	status, err := c.post(ctx, "/internal/rw/account-status", map[string]string{"uuid": id}, &result)
	if err != nil || status != http.StatusOK || !result.Success || result.Data.Active == nil {
		return false, errors.New("Core account status unavailable")
	}
	return *result.Data.Active, nil
}
