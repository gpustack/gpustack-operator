package registryexport

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Values are what a profile's repositoryPrefix placeholders resolve against: the forger's
// namespace and name, and the role and generation whose sandbox wrote the tree.
type Values struct {
	Namespace  string
	Forger     string
	Role       string
	Generation int64
}

// repositoryPattern is the OCI distribution grammar of a repository name: lowercase words
// separated by single slashes.
var repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)

// ResolveRepository resolves the four placeholders of a profile's repositoryPrefix and refuses
// anything that is not an OCI repository name. Admission checked the prefix's syntax; a hand edit
// of the object bypasses admission, so the resolved name is checked again here.
func ResolveRepository(prefix string, v Values) (string, error) {
	repo := strings.NewReplacer(
		"{namespace}", v.Namespace,
		"{forger}", v.Forger,
		"{role}", v.Role,
		"{generation}", strconv.FormatInt(v.Generation, 10),
	).Replace(prefix)
	if strings.ContainsAny(repo, "{}") {
		return "", fmt.Errorf("the resolved repository still carries a brace")
	}
	if !repositoryPattern.MatchString(repo) {
		return "", fmt.Errorf("the resolved repository is not an OCI repository name")
	}

	return repo, nil
}

// RegistryHost is the host a profile's endpoint names: a plain https address. An OCI reference
// carries a host and nothing else, so a userinfo, a path, a query or a fragment is refused, as is
// another scheme: the export never turns TLS verification off.
func RegistryHost(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	switch {
	case err != nil, u.Scheme != "https", u.Host == "", u.User != nil,
		u.RawQuery != "", u.Fragment != "", u.Path != "" && u.Path != "/":
		return "", fmt.Errorf("the endpoint is not a plain https host")
	}

	return u.Host, nil
}
