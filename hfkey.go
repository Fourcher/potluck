package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Gated models. Some Hugging Face repositories ("gated") let anyone list their files but only
// hand them to a signed-in account that has accepted the repository's terms on its page. The
// person adds their own Hugging Face key once (Models page, on the main computer); Potluck
// sends it only to huggingface.co, never anywhere else (the file servers huggingface.co
// redirects to get a signed link instead, and Go drops the key on a redirect to another host).
// Helpers get it with each download they are asked to make and keep it in memory only.

var (
	hfKeyMu sync.Mutex
	hfKey   string // the main computer's key, for its own requests
)

func setHFKey(k string) {
	hfKeyMu.Lock()
	hfKey = strings.TrimSpace(k)
	hfKeyMu.Unlock()
	// Listings made without the key hide a gated repository's checksums: read them again.
	treeCacheMu.Lock()
	clear(treeCache)
	treeCacheMu.Unlock()
}

func currentHFKey() string {
	hfKeyMu.Lock()
	defer hfKeyMu.Unlock()
	return hfKey
}

type hfKeyCtx struct{}

// withHFKey carries a key handed over with a request (on a helper) to the downloads it starts.
func withHFKey(ctx context.Context, k string) context.Context {
	if k == "" {
		return ctx
	}
	return context.WithValue(ctx, hfKeyCtx{}, k)
}

// isHF: only Hugging Face's own site ever sees the key.
func isHF(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (h == "huggingface.co" || h == "hf.co")
}

// hfAuth adds the key to a request for huggingface.co, from the request's context or this
// computer's own setting.
func hfAuth(req *http.Request) {
	if !isHF(req.URL) {
		return
	}
	k, _ := req.Context().Value(hfKeyCtx{}).(string)
	if k == "" {
		k = currentHFKey()
	}
	if k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
}

// hfDenied explains a refusal from Hugging Face in the person's terms.
func hfDenied(req *http.Request, status int) string {
	if !isHF(req.URL) || (status != http.StatusUnauthorized && status != http.StatusForbidden) {
		return ""
	}
	repo := ""
	if p := strings.Split(strings.Trim(req.URL.Path, "/"), "/"); len(p) >= 2 {
		if p[0] == "api" && len(p) >= 4 {
			repo = p[2] + "/" + p[3]
		} else {
			repo = p[0] + "/" + p[1]
		}
	}
	has := req.Header.Get("Authorization") != ""
	if has {
		return "Hugging Face refused your key for " + repo + ": open https://huggingface.co/" + repo + " while signed in, accept its terms, and check the key may read gated repositories"
	}
	return repo + " is a gated model: open https://huggingface.co/" + repo + " while signed in, accept its terms, then add your Hugging Face key on Potluck's Models page"
}

// ---------- Sign in with Hugging Face (OAuth 2.0 + PKCE S256) ----------

var (
	hfOAuthAuthURL     = "https://huggingface.co/oauth/authorize"
	hfOAuthTokenURL    = "https://huggingface.co/oauth/token"
	hfOAuthUserInfoURL = "https://huggingface.co/oauth/userinfo"
	hfOAuthClient      = &http.Client{Timeout: 30 * time.Second}
)

type hfOAuthPending struct {
	verifier    string
	redirectURI string
	clientID    string
	expires     time.Time
}

var (
	hfOAuthMu      sync.Mutex
	hfOAuthPendingMap = map[string]hfOAuthPending{}
)

// newPKCE creates a cryptographically random RFC 7636 PKCE verifier and its S256 code challenge.
func newPKCE() (verifier, challenge string, err error) {
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// hfOAuthClientID returns the configured Hugging Face OAuth client ID (from request, config, or env).
func (h *Host) hfOAuthClientID(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if h != nil && h.cfg != nil {
		if s := strings.TrimSpace(h.cfg.Get().HFOAuthClientID); s != "" {
			return s
		}
	}
	return strings.TrimSpace(os.Getenv("POTLUCK_HF_OAUTH_CLIENT_ID"))
}

// hfOAuthRedirectURI is the local panel callback address for Hugging Face OAuth.
func hfOAuthRedirectURI() string {
	return "http://127.0.0.1:" + strconv.Itoa(portUI) + "/api/hf/oauth/callback"
}

// StartHFOAuth begins an OAuth 2.0 Authorization Code + PKCE (S256) flow with Hugging Face.
func (h *Host) StartHFOAuth(clientID, redirectURI string) (authURL, state string, err error) {
	cid := h.hfOAuthClientID(clientID)
	if cid == "" {
		return "", "", errors.New("Hugging Face OAuth is not configured: set hfOAuthClientID in settings or POTLUCK_HF_OAUTH_CLIENT_ID")
	}
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = hfOAuthRedirectURI()
	} else {
		pu, perr := url.Parse(redirectURI)
		if perr != nil || pu.Scheme != "http" || pu.Host == "" {
			return "", "", errors.New("redirect URI must be a local loopback http address")
		}
		host := strings.ToLower(pu.Hostname())
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", "", errors.New("redirect URI must point to this computer (127.0.0.1 or localhost)")
		}
	}
	verifier, challenge, err := newPKCE()
	if err != nil {
		return "", "", err
	}
	var stBytes [24]byte
	if _, err := rand.Read(stBytes[:]); err != nil {
		return "", "", err
	}
	state = base64.RawURLEncoding.EncodeToString(stBytes[:])

	now := time.Now()
	hfOAuthMu.Lock()
	for k, v := range hfOAuthPendingMap {
		if now.After(v.expires) {
			delete(hfOAuthPendingMap, k)
		}
	}
	if len(hfOAuthPendingMap) >= 64 {
		// Evict oldest pending flow to keep the map bounded.
		var oldestKey string
		var oldestExp time.Time
		for k, v := range hfOAuthPendingMap {
			if oldestKey == "" || v.expires.Before(oldestExp) {
				oldestKey, oldestExp = k, v.expires
			}
		}
		if oldestKey != "" {
			delete(hfOAuthPendingMap, oldestKey)
		}
	}
	hfOAuthPendingMap[state] = hfOAuthPending{
		verifier:    verifier,
		redirectURI: redirectURI,
		clientID:    cid,
		expires:     now.Add(10 * time.Minute),
	}
	hfOAuthMu.Unlock()

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", cid)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "openid profile read-repos")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	return hfOAuthAuthURL + "?" + q.Encode(), state, nil
}

// HFOAuthResult is returned after exchanging an OAuth authorization code for a Hugging Face token.
type HFOAuthResult struct {
	User  string `json:"user,omitempty"`
	Scope string `json:"scope,omitempty"`
}

// CompleteHFOAuth validates the one-time OAuth state, exchanges the authorization code using the
// PKCE verifier, and stores the resulting Hugging Face access token in Config.HFKey and memory.
func (h *Host) CompleteHFOAuth(ctx context.Context, state, code string) (*HFOAuthResult, error) {
	state, code = strings.TrimSpace(state), strings.TrimSpace(code)
	if state == "" || code == "" {
		return nil, errors.New("missing OAuth state or authorization code")
	}
	hfOAuthMu.Lock()
	p, ok := hfOAuthPendingMap[state]
	delete(hfOAuthPendingMap, state) // one-time use
	hfOAuthMu.Unlock()
	if !ok || time.Now().After(p.expires) {
		return nil, errors.New("that Hugging Face sign-in request has expired or was already used; start sign-in again")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.redirectURI)
	form.Set("client_id", p.clientID)
	form.Set("code_verifier", p.verifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hfOAuthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := hfOAuthClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Hugging Face OAuth token endpoint: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var tok struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &tok)
	if res.StatusCode != http.StatusOK || tok.AccessToken == "" {
		msg := tok.ErrorDesc
		if msg == "" {
			msg = tok.Error
		}
		if msg == "" {
			msg = res.Status
		}
		return nil, fmt.Errorf("Hugging Face sign-in failed: %s", msg)
	}

	setHFKey(tok.AccessToken)
	if h != nil && h.cfg != nil {
		h.cfg.Update(func(c *Config) { c.HFKey = tok.AccessToken })
	}

	out := &HFOAuthResult{Scope: tok.Scope}
	// Best-effort fetch of signed-in username for display.
	if ureq, err := http.NewRequestWithContext(ctx, http.MethodGet, hfOAuthUserInfoURL, nil); err == nil {
		ureq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		if ures, err := hfOAuthClient.Do(ureq); err == nil {
			defer ures.Body.Close()
			if ures.StatusCode == http.StatusOK {
				var ui struct {
					PreferredUsername string `json:"preferred_username"`
					Name              string `json:"name"`
				}
				if json.NewDecoder(io.LimitReader(ures.Body, 1<<16)).Decode(&ui) == nil {
					if ui.PreferredUsername != "" {
						out.User = ui.PreferredUsername
					} else {
						out.User = ui.Name
					}
				}
			}
		}
	}
	return out, nil
}
