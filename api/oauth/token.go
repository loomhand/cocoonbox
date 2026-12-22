package oauth

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/projecteru2/core/log"

	"github.com/loomhand/cocoonbox/api/users"
	"github.com/loomhand/cocoonbox/api/utils"
)

const (
	maxForm        = 64 << 10
	minVerifierLen = 43
	maxVerifierLen = 128
	unnamedClient  = "Unnamed client"
)

// ServeToken redeems a code or a refresh token for an access token and a new refresh token, and a first-party client's code for a device token.
func (s *Service) ServeToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, invalidRequest, "the body must be a form")
		return
	}
	f := r.PostForm
	if resource := f.Get("resource"); resource != "" && !s.covers(resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+s.resource)
		return
	}
	clientID := cmp.Or(f.Get("client_id"), basicUser(r))
	access, refresh := randomToken(AccessPrefix), randomToken(refreshPrefix)
	if f.Get("grant_type") == refreshToken {
		access, refresh = s.successors(f.Get(refreshToken))
	}
	tokens := issued{access: utils.HashHex(access), refresh: utils.HashHex(refresh)}
	var (
		err      error
		accounts bool
	)
	switch f.Get("grant_type") {
	case authorizationCode:
		var redeemed code
		redeemed, err = s.store.redeem(r.Context(), utils.HashHex(f.Get(codeParam)), grantPrefix+utils.RandomHex(grantIDBytes), tokens, func(c code) error {
			if time.Now().After(c.expiresAt) || c.client.id != clientID || c.redirectURI != f.Get("redirect_uri") || !verifies(f.Get("code_verifier"), c.challenge) {
				return errInvalidGrant
			}
			return nil
		})
		if err == nil && redeemed.client.firstParty {
			s.serveDevice(w, r, redeemed)
			return
		}
		accounts = redeemed.allAccounts
	case refreshToken:
		accounts, err = s.store.refresh(r.Context(), utils.HashHex(f.Get(refreshToken)), clientID, tokens)
		if refused, ok := errors.AsType[*refusal](err); ok && refused.reason == refusedReplayed {
			s.accounts.EndCredential(r.Context(), refused.grant)
		}
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
		return
	}
	switch {
	case errors.Is(err, errInvalidGrant):
		log.WithFunc("oauth.Service.ServeToken").Warnf(r.Context(), "refused %s grant of client %q: %v", f.Get("grant_type"), clientID, err)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code or refresh token is invalid, expired, spent, or for another client")
		return
	case err != nil:
		log.WithFunc("oauth.Service.ServeToken").Error(r.Context(), err, "issue tokens")
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "issuing tokens failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(accessTTL.Seconds()),
		refreshToken:   refresh,
		scopeParam:     grantedScope(accounts),
	})
}

// ServeRegister registers a public client without storing it: the client id carries its name and redirect URIs, signed.
func (s *Service) ServeRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxForm), &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "the body must be a JSON client metadata object")
		return
	}
	name := cmp.Or(strings.TrimSpace(req.ClientName), unnamedClient)
	if err := checkClient(name, req.RedirectURIs); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
		return
	}
	id := s.register(name, req.RedirectURIs)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  id,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                name,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                grantTypes,
		"response_types":             []string{codeParam},
		"token_endpoint_auth_method": authNone,
		scopeParam:                   agentScopes,
	})
}

// ServeRevoke ends the grant of an access or refresh token its client sends, or a device token; an unknown token is no error (RFC 7009).
func (s *Service) ServeRevoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, invalidRequest, "the body must be a form")
		return
	}
	token := r.PostForm.Get("token")
	var err error
	switch {
	case strings.HasPrefix(token, AccessPrefix), strings.HasPrefix(token, refreshPrefix):
		var revoked string
		if revoked, err = s.store.revokeByToken(r.Context(), utils.HashHex(token), cmp.Or(r.PostForm.Get("client_id"), basicUser(r))); revoked != "" {
			s.accounts.EndCredential(r.Context(), revoked)
		}
	case strings.HasPrefix(token, users.TokenPrefix):
		err = s.accounts.RevokeDeviceSHA256(r.Context(), utils.HashHex(token))
	}
	if err != nil {
		log.WithFunc("oauth.Service.ServeRevoke").Error(r.Context(), err, "revoke token")
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "revoking failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) successors(refresh string) (access, next string) {
	derive := func(prefix string) string {
		h := hmac.New(sha256.New, s.key)
		h.Write([]byte("successor " + prefix + " " + refresh))
		return prefix + hex.EncodeToString(h.Sum(nil))
	}
	return derive(AccessPrefix), derive(refreshPrefix)
}

// serveDevice answers a first-party client's redeemed code with a new device token, which never expires and has no refresh token.
func (s *Service) serveDevice(w http.ResponseWriter, r *http.Request, c code) {
	token, err := s.accounts.IssueDevice(r.Context(), c.user, c.client.id, c.label)
	switch {
	case errors.Is(err, users.ErrNotFound):
		log.WithFunc("oauth.Service.serveDevice").Warnf(r.Context(), "refused the device token of client %q: user %s is disabled or gone", c.client.id, c.user)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the account is disabled or gone")
		return
	case err != nil:
		log.WithFunc("oauth.Service.serveDevice").Error(r.Context(), err, "issue device token")
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "issuing the device token failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", scopeParam: AccountScope})
}

func verifies(verifier, challenge string) bool {
	if len(verifier) < minVerifierLen || len(verifier) > maxVerifierLen {
		return false
	}
	return utils.Challenge(verifier) == challenge
}
