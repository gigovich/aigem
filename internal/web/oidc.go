package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// OIDCConfig makes the daemon accept only a Bearer ID token from Issuer, issued to ClientID, for a
// subject in Allow. The daemon's own token and browser cookie are then not accepted.
type OIDCConfig struct {
	Issuer   string
	ClientID string
	Allow    []string
}

type oidcGate struct {
	verifier *oidc.IDTokenVerifier
	clientID string
	allow    []string
}

func newOIDC(ctx context.Context, c OIDCConfig) (*oidcGate, error) {
	if len(c.Allow) == 0 {
		return nil, errors.New("web: OIDC needs at least one allowed subject")
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, &http.Client{Timeout: 10 * time.Second}), c.Issuer)
	if err != nil {
		return nil, fmt.Errorf("web: OIDC discovery for %s: %w", c.Issuer, err)
	}
	return &oidcGate{
		verifier: provider.Verifier(&oidc.Config{ClientID: c.ClientID}),
		clientID: c.ClientID,
		allow:    c.Allow,
	}, nil
}

func (g *oidcGate) check(r *http.Request) (int, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return http.StatusUnauthorized, errors.New("no bearer token")
	}
	tok, err := g.verifier.Verify(r.Context(), strings.TrimSpace(raw))
	if err != nil {
		return http.StatusUnauthorized, err
	}
	var claims struct {
		AZP string `json:"azp"`
	}
	if err := tok.Claims(&claims); err != nil {
		return http.StatusUnauthorized, err
	}
	if claims.AZP != g.clientID {
		return http.StatusUnauthorized, fmt.Errorf("azp %q is not this client", claims.AZP)
	}
	if !slices.Contains(g.allow, tok.Subject) {
		return http.StatusForbidden, fmt.Errorf("subject %q is not allowed", tok.Subject)
	}
	return 0, nil
}
