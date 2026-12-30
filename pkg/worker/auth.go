package worker

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/union"
	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"
)

const aggregatorUserName = "system:aggregator"

func applyAPIServerAuth(
	apiSrvCfg *genericapiserver.RecommendedConfig,
	authn *genericoptions.DelegatingAuthenticationOptions,
	authz *genericoptions.DelegatingAuthorizationOptions,
) error {
	if authn != nil {
		if err := authn.ApplyTo(&apiSrvCfg.Authentication, apiSrvCfg.SecureServing, nil); err != nil {
			return fmt.Errorf("apply authentication config: %w", err)
		}
		apiSrvCfg.Authentication.Authenticator = wrapPathScopedAnonymousAuthenticator(apiSrvCfg.Authentication.Authenticator)
	}

	if authz != nil {
		if err := authz.ApplyTo(&apiSrvCfg.Authorization); err != nil {
			return fmt.Errorf("apply authorization config: %w", err)
		}
		apiSrvCfg.Authorization.Authorizer = wrapAggregatorOpenAPIAuthorizer(apiSrvCfg.Authorization.Authorizer)
	}

	return nil
}

// wrapPathScopedAnonymousAuthenticator restricts anonymous authentication to the
// explicit probe, admission webhook, and loopback debug/Swagger path allowlist.
// DelegatingAuthenticationOptions.ApplyTo enables anonymous authentication globally,
// so credential-less requests to all other paths must be rejected here with 401.
func wrapPathScopedAnonymousAuthenticator(authn authenticator.Request) authenticator.Request {
	if authn == nil {
		return nil
	}

	return authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
		resp, ok, err := authn.AuthenticateRequest(req)
		if err != nil || !ok || resp == nil || resp.User == nil {
			return resp, ok, err
		}

		if resp.User.GetName() == user.Anonymous {
			if req == nil || req.URL == nil || !isAnonymousAllowedPath(req.URL.Path) {
				return nil, false, nil
			}
		}

		return resp, ok, err
	})
}

func isAnonymousAllowedPath(p string) bool {
	if !strings.HasPrefix(p, "/") || hasUnsafePathSegment(p) {
		return false
	}

	switch p {
	case "/livez", "/readyz", "/openapi", "/swagger":
		return true
	}

	return strings.HasPrefix(p, "/validate-") ||
		strings.HasPrefix(p, "/mutate-") ||
		strings.HasPrefix(p, "/debug/") ||
		strings.HasPrefix(p, "/swagger/")
}

func hasUnsafePathSegment(p string) bool {
	if strings.Contains(p, "//") {
		return true
	}

	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}

	return false
}

func wrapAggregatorOpenAPIAuthorizer(authz authorizer.Authorizer) authorizer.Authorizer {
	if authz == nil {
		return aggregatorOpenAPIAuthorizer{}
	}

	return union.New(aggregatorOpenAPIAuthorizer{}, authz)
}

// aggregatorOpenAPIAuthorizer allows the authenticated Kubernetes API aggregator
// to read /openapi/v2 and /openapi/v3/* even when SubjectAccessReview does not
// grant system:discovery to system:authenticated.
type aggregatorOpenAPIAuthorizer struct{}

func (aggregatorOpenAPIAuthorizer) Authorize(_ context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	if attrs == nil || attrs.IsResourceRequest() {
		return authorizer.DecisionNoOpinion, "", nil
	}
	if attrs.GetVerb() != "get" {
		return authorizer.DecisionNoOpinion, "", nil
	}
	if attrs.GetUser() == nil || attrs.GetUser().GetName() != aggregatorUserName {
		return authorizer.DecisionNoOpinion, "", nil
	}
	if isAggregatorOpenAPIPath(attrs.GetPath()) {
		return authorizer.DecisionAllow, "", nil
	}

	return authorizer.DecisionNoOpinion, "", nil
}

func isAggregatorOpenAPIPath(p string) bool {
	if hasUnsafePathSegment(p) {
		return false
	}

	return p == "/openapi/v2" || p == "/openapi/v3" || strings.HasPrefix(p, "/openapi/v3/")
}
