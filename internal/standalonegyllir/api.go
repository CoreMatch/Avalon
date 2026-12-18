package standalonegyllir

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

var unavailable = errors.New("rw_dependency_unavailable")

type socketDecision string

func (e socketDecision) Error() string { return string(e) }

func decisionCode(err error) string {
	var decision socketDecision
	if errors.As(err, &decision) {
		return string(decision)
	}
	return unavailable.Error()
}

type api struct {
	config Config
	secret string
	http   *http.Client

	mu        sync.Mutex
	token     string
	refreshAt time.Time
}

func newAPI(c Config, secret string) (*api, error) {
	for _, root := range []*string{&c.APIURL, &c.CoreURL} {
		*root = strings.TrimRight(*root, "/")
		u, err := url.Parse(*root)
		if err != nil || u.Hostname() == "" || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("standalone Gyllir API and Core require HTTPS roots")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &api{config: c, secret: secret, http: &http.Client{
		Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (a *api) credential(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.token != "" && time.Now().Before(a.refreshAt) {
		return a.token, nil
	}
	form := url.Values{
		"grant_type": {"client_credentials"}, "resource": {a.config.APIURL},
		"scope": {"rw_challenge_register rw_challenge_consume"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.config.CoreURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(a.config.ClientID, a.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var result struct {
		Token     string `json:"access_token"`
		Type      string `json:"token_type"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := a.call(req, &result); err != nil {
		return "", unavailable
	}
	if result.Token == "" || strings.ContainsAny(result.Token, " \t,\r\n") ||
		!strings.EqualFold(result.Type, "Bearer") || result.ExpiresIn < 1 {
		return "", unavailable
	}
	a.token = result.Token
	a.refreshAt = time.Now().Add(time.Duration(min(result.ExpiresIn/2, 1800)) * time.Second)
	return a.token, nil
}

func (a *api) post(ctx context.Context, path string, body any, output any) error {
	token, err := a.credential(ctx)
	if err != nil {
		return err
	}
	value, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.config.APIURL+path, bytes.NewReader(value))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return a.call(req, output)
}

var pending = errors.New("Gyllir approval pending")

func (a *api) call(req *http.Request, data any) error {
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const limit = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return unavailable
	}
	var result struct {
		Success bool            `json:"success"`
		Code    string          `json:"code"`
		Data    json.RawMessage `json:"data"`
		Meta    struct {
			RequestID string `json:"request_id"`
		} `json:"meta"`
	}
	if json.Unmarshal(body, &result) != nil || result.Meta.RequestID == "" {
		return unavailable
	}
	if !result.Success {
		switch result.Code {
		case "rw_request_invalid", "rw_selection_invalid", "rw_attempt_expired",
			"rw_attempt_unknown", "rw_attempt_conflict", "rw_identity_conflict", "rw_auth_refused":
			return socketDecision(result.Code)
		default:
			return unavailable
		}
	}
	if resp.StatusCode == http.StatusAccepted {
		var empty map[string]json.RawMessage
		if json.Unmarshal(result.Data, &empty) == nil && empty != nil && len(empty) == 0 {
			return pending
		}
	}
	if resp.StatusCode != http.StatusOK || len(result.Data) == 0 || result.Data[0] != '{' || json.Unmarshal(result.Data, data) != nil {
		return unavailable
	}
	return nil
}

func (a *api) register(ctx context.Context, hello selection, attempt proof) (time.Time, error) {
	body := struct {
		proof
		Lobby string `json:"lobby_id"`
		Host  string `json:"host"`
		Port  int    `json:"port"`
	}{attempt, hello.Lobby, hello.Host, hello.Port}
	var result struct {
		Expires time.Time `json:"expires_at"`
	}
	err := a.post(ctx, "/v1/session/challenges/register", body, &result)
	return result.Expires, err
}

func (a *api) consume(ctx context.Context, attempt proof) (*Identity, error) {
	var result struct {
		Issuer  string   `json:"issuer"`
		Profile Identity `json:"selected_profile"`
	}
	err := a.post(ctx, "/v1/session/challenges/consume", attempt, &result)
	if errors.Is(err, pending) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id := result.Profile.ID
	name := result.Profile.Name
	raw, err := hex.DecodeString(id)
	if result.Issuer != a.config.Issuer || err != nil || len(raw) != 16 || id != hex.EncodeToString(raw) ||
		id == strings.Repeat("0", 32) || name == "" || utf8.RuneCountInString(name) > 32 ||
		strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return nil, unavailable
	}
	return &result.Profile, nil
}
