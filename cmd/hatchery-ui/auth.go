package main

import (
	"context"
	"net/http"
	"strings"
)

const (
	headerTailscaleUserLogin = "Tailscale-User-Login"
	defaultDevLocalUser      = "dev-admin@localhost"
)

type identityContextKey struct{}

type authIdentity struct {
	Login    string
	IsAdmin  bool
	DevLocal bool
}

type authenticator struct {
	allowedUsers     map[string]struct{}
	adminUsers       map[string]struct{}
	devLocal         bool
	devLocalReadOnly bool
}

func newAuthenticator(allowedUsers, adminUsers []string, devLocal, devLocalReadOnly bool) *authenticator {
	return &authenticator{
		allowedUsers:     toLowerSet(allowedUsers),
		adminUsers:       toLowerSet(adminUsers),
		devLocal:         devLocal,
		devLocalReadOnly: devLocalReadOnly,
	}
}

func toLowerSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		if trimmed := strings.ToLower(strings.TrimSpace(item)); trimmed != "" {
			out[trimmed] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *authenticator) resolveIdentity(r *http.Request) (authIdentity, bool) {
	login := strings.TrimSpace(r.Header.Get(headerTailscaleUserLogin))
	if login == "" {
		if !a.devLocal {
			return authIdentity{}, false
		}
		return authIdentity{
			Login:    defaultDevLocalUser,
			IsAdmin:  !a.devLocalReadOnly,
			DevLocal: true,
		}, true
	}

	lower := strings.ToLower(login)
	if len(a.allowedUsers) > 0 {
		if _, ok := a.allowedUsers[lower]; !ok {
			return authIdentity{}, false
		}
	}
	_, isAdmin := a.adminUsers[lower]
	return authIdentity{
		Login:   login,
		IsAdmin: isAdmin,
	}, true
}

func (a *authenticator) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := a.resolveIdentity(r)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized: valid Tailscale identity required")
			return
		}
		ctx := withIdentity(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *authenticator) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := identityFromContext(r.Context())
		if !ok {
			id, ok = a.resolveIdentity(r)
			if !ok {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized: valid Tailscale identity required")
				return
			}
		}
		if !id.IsAdmin {
			writeJSONError(w, http.StatusForbidden, "forbidden: admin role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withIdentity(ctx context.Context, id authIdentity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

func identityFromContext(ctx context.Context) (authIdentity, bool) {
	id, ok := ctx.Value(identityContextKey{}).(authIdentity)
	return id, ok
}
