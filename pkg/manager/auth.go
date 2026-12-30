package manager

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/authenticatorfactory"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	"k8s.io/apiserver/pkg/endpoints/request"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	authenticationv1 "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationv1 "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	klog "k8s.io/klog/v2"
)

const (
	defaultAuthnCacheTTL            = 10 * time.Second
	defaultAuthnTokenRequestTimeout = 10 * time.Second
	defaultAuthzAllowCacheTTL       = 10 * time.Second
	defaultAuthzDenyCacheTTL        = 10 * time.Second
)

// AuthFilter authenticates and authorizes incoming HTTP requests against Kubernetes
// using TokenReview and non-resource SubjectAccessReview.
type AuthFilter struct {
	disabled      bool
	audiences     authenticator.Audiences
	authenticator authenticator.Request
	authorizer    authorizer.Authorizer
}

// NewAuthFilter constructs an AuthFilter backed by Kubernetes TokenReview and SubjectAccessReview.
// Anonymous authentication is explicitly disabled so requests without valid credentials receive 401.
func NewAuthFilter(restConfig *rest.Config, httpClient *http.Client) (*AuthFilter, error) {
	return NewAuthFilterForAudiences(restConfig, httpClient, nil)
}

// NewAuthFilterForAudiences constructs an AuthFilter backed by Kubernetes TokenReview and
// SubjectAccessReview, binding token validation to audiences when non-empty.
// Anonymous authentication is explicitly disabled so requests without valid credentials receive 401.
func NewAuthFilterForAudiences(restConfig *rest.Config, httpClient *http.Client, audiences []string) (*AuthFilter, error) {
	if restConfig == nil || restConfig.Host == "" {
		return nil, errors.New("rest config with host is required")
	}

	var auds authenticator.Audiences
	if len(audiences) > 0 {
		auds = make(authenticator.Audiences, 0, len(audiences))
		for _, aud := range audiences {
			aud = strings.TrimSpace(aud)
			if aud == "" {
				return nil, errors.New("audience must not be empty")
			}
			auds = append(auds, aud)
		}
	}

	cfg := rest.CopyConfig(restConfig)
	if httpClient == nil {
		var err error
		httpClient, err = rest.HTTPClientFor(cfg)
		if err != nil {
			return nil, fmt.Errorf("create auth http client: %w", err)
		}
	}

	authnClient, err := authenticationv1.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("create authentication client: %w", err)
	}
	authzClient, err := authorizationv1.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("create authorization client: %w", err)
	}

	authnCfg := authenticatorfactory.DelegatingAuthenticatorConfig{
		Anonymous:                &apiserver.AnonymousAuthConfig{Enabled: false},
		TokenAccessReviewClient:  authnClient,
		TokenAccessReviewTimeout: defaultAuthnTokenRequestTimeout,
		CacheTTL:                 defaultAuthnCacheTTL,
		WebhookRetryBackoff:      genericoptions.DefaultAuthWebhookRetryBackoff(),
		APIAudiences:             auds,
	}
	authn, _, err := authnCfg.New()
	if err != nil {
		return nil, fmt.Errorf("create delegating authenticator: %w", err)
	}

	authzCfg := authorizerfactory.DelegatingAuthorizerConfig{
		SubjectAccessReviewClient: authzClient,
		AllowCacheTTL:             defaultAuthzAllowCacheTTL,
		DenyCacheTTL:              defaultAuthzDenyCacheTTL,
		WebhookRetryBackoff:       genericoptions.DefaultAuthWebhookRetryBackoff(),
	}
	authz, err := authzCfg.New()
	if err != nil {
		return nil, fmt.Errorf("create delegating authorizer: %w", err)
	}

	return &AuthFilter{
		audiences:     auds,
		authenticator: authn,
		authorizer:    authz,
	}, nil
}

// NewAuthFilterWith constructs an AuthFilter with explicit authenticator and authorizer implementations.
func NewAuthFilterWith(authn authenticator.Request, authz authorizer.Authorizer) (*AuthFilter, error) {
	if authn == nil {
		return nil, errors.New("authenticator is required")
	}
	if authz == nil {
		return nil, errors.New("authorizer is required")
	}

	return &AuthFilter{
		authenticator: authn,
		authorizer:    authz,
	}, nil
}

// NewDisabledAuthFilter returns an AuthFilter that passes requests through without authentication or authorization.
func NewDisabledAuthFilter() *AuthFilter {
	return &AuthFilter{disabled: true}
}

// Disabled reports whether authentication and authorization are explicitly disabled on this filter.
// A nil filter fails closed and returns false.
func (f *AuthFilter) Disabled() bool {
	return f != nil && f.disabled
}

// Wrap returns an http.Handler that enforces TokenReview authentication and non-resource
// SubjectAccessReview authorization before invoking next.
// A disabled filter returns next directly. A nil or unconfigured filter fails closed with 401.
func (f *AuthFilter) Wrap(next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	if f == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		})
	}
	if f.disabled {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.authenticator == nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		authReq := r
		if len(f.audiences) > 0 {
			authReq = r.WithContext(authenticator.WithAudiences(r.Context(), f.audiences))
		}

		resp, ok, err := f.authenticator.AuthenticateRequest(authReq)
		if err != nil {
			klog.V(4).InfoS("authenticate request failed", "err", err, "method", r.Method, "path", r.URL.Path)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		if !ok || resp == nil || resp.User == nil {
			klog.V(4).InfoS("unauthenticated request", "method", r.Method, "path", r.URL.Path)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		if len(f.audiences) > 0 && (len(resp.Audiences) == 0 || len(f.audiences.Intersect(resp.Audiences)) == 0) {
			klog.V(4).InfoS("audience mismatch", "method", r.Method, "path", r.URL.Path)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		if f.authorizer == nil {
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}

		attrs := authorizer.AttributesRecord{
			User:            resp.User,
			Verb:            strings.ToLower(r.Method),
			Path:            r.URL.Path,
			ResourceRequest: false,
		}

		decision, reason, err := f.authorizer.Authorize(r.Context(), attrs)
		if err != nil {
			klog.ErrorS(err, "authorize request", "user", resp.User.GetName(), "verb", attrs.Verb, "path", attrs.Path)
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		if decision != authorizer.DecisionAllow {
			klog.V(4).InfoS("unauthorized request", "user", resp.User.GetName(), "verb", attrs.Verb, "path", attrs.Path, "reason", reason)
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r.WithContext(request.WithUser(r.Context(), resp.User)))
	})
}
