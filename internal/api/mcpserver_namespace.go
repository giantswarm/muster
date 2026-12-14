package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
)

// mcpServerKeySeparator separates the namespace from the name in the key of a
// server outside muster's namespace. Neither a namespace nor an object name
// can hold it.
const mcpServerKeySeparator = "/"

// ErrShadowedServer reports a server outside muster's namespace whose exposed
// names a server whose names carry no namespace can take (ShadowingServer).
var ErrShadowedServer = errors.New("an MCPServer outside muster's namespace may not share its exposed names with a server whose names carry no namespace")

// ErrIdentityOutsideNamespace reports a server outside muster's namespace that
// asks muster for an identity: the person's token, muster's own signature, a
// family or an audience in the login.
var ErrIdentityOutsideNamespace = errors.New("an MCPServer outside muster's namespace gets no identity from muster")

// MCPServerKey returns the key muster registers, exposes and stores a server
// under. A server in muster's namespace, or one without a namespace, keeps
// its bare name (in filesystem mode every server does: the caller passes no
// namespace there), so no tool name, toolset, workflow,
// skill or stored sign-in changes. A server outside muster's namespace always
// carries its namespace: "<namespace>/<name>".
func MCPServerKey(namespace, name, musterNamespace string) string {
	if namespace == "" || namespace == musterNamespace {
		return name
	}
	return namespace + mcpServerKeySeparator + name
}

// SplitMCPServerKey returns the namespace and the name of a key from
// MCPServerKey. The namespace is empty for a server of muster's namespace.
func SplitMCPServerKey(key string) (namespace, name string) {
	if ns, n, ok := strings.Cut(key, mcpServerKeySeparator); ok {
		return ns, n
	}
	return "", key
}

// MCPServerObject returns the namespace and the name of the MCPServer object
// a key names. musterNamespace is the namespace of a bare key.
func MCPServerObject(key, musterNamespace string) (namespace, name string) {
	namespace, name = SplitMCPServerKey(key)
	if namespace == "" {
		namespace = musterNamespace
	}
	return namespace, name
}

// ShadowingServer returns the first, by name, of the servers among servers
// that may take the exposed names of the server named name, with toolPrefix,
// in namespace. The server that names carry no namespace segment for wins:
// the caller refuses the other, whatever the order in which they appear.
//
//   - In an organization's namespace (any namespace that is neither muster's
//     nor a platform namespace) every exposed name starts with
//     "<namespace>_" (MCPServerExposedPrefix), and a namespace name holds no
//     '_'. A server of muster's namespace or of a platform namespace can take
//     one only when its exposed prefix (its toolPrefix, else its name) or its
//     family name is namespace or starts with "<namespace>_".
//   - In a platform namespace (IsPlatformNamespace) the exposed names carry
//     the server's own prefix only, as those of muster's namespace do. A
//     server of muster's namespace takes them when its exposed prefix or
//     family name overlaps the server's prefix: equal, or one of the two is
//     the other followed by '_' and more (a tool "hub_op" of a server
//     prefixed "git" is exposed as "x_git_hub_op", the name the tool "op" of
//     a server prefixed "git_hub" gets). A server of another platform
//     namespace that sorts first by name takes them too, so that of two
//     platform namespaces exactly one server runs.
func ShadowingServer(namespace, name, toolPrefix, musterNamespace string, servers []MCPServerInfo) (string, bool) {
	if namespace == "" || namespace == musterNamespace {
		return "", false
	}
	platform := IsPlatformNamespace(namespace)
	own := toolPrefix
	if own == "" {
		own = name
	}
	takes := func(head string) bool {
		if platform {
			return prefixesOverlap(head, own)
		}
		return head == namespace || strings.HasPrefix(head, namespace+"_")
	}
	var shadowing []string
	for _, server := range servers {
		if !winsOver(server.Namespace, namespace, musterNamespace) {
			continue
		}
		prefix := server.ToolPrefix
		if prefix == "" {
			prefix = server.Name
		}
		heads := []string{prefix}
		if server.Family != nil && server.Family.Name != "" {
			heads = append(heads, server.Family.Name)
		}
		for _, head := range heads {
			if takes(head) {
				shadowing = append(shadowing, server.Name)
				break
			}
		}
	}
	if len(shadowing) == 0 {
		return "", false
	}
	sort.Strings(shadowing)
	return shadowing[0], true
}

// winsOver reports whether a server of namespace keeps its exposed names
// against one of other (neither empty nor muster's): a server of muster's
// namespace (or without one) always; a server of a platform namespace
// against an organization's, and against another platform namespace's when
// its namespace sorts first.
func winsOver(namespace, other, musterNamespace string) bool {
	switch {
	case namespace == "" || namespace == musterNamespace:
		return true
	case !IsPlatformNamespace(namespace):
		return false
	case IsPlatformNamespace(other):
		return namespace < other
	default:
		return true
	}
}

// prefixesOverlap reports whether two exposed prefixes can give one exposed
// name: they are equal, or one is the other followed by '_' and more.
func prefixesOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"_") || strings.HasPrefix(b, a+"_")
}

// IsTenantMCPServerKey reports whether a key names a server outside muster's
// namespace.
func IsTenantMCPServerKey(key string) bool {
	return strings.Contains(key, mcpServerKeySeparator)
}

// MCPServerExposedPrefix returns the prefix of the exposed names of a server
// (without the muster prefix): its toolPrefix, or its name when it has none,
// and for a server outside muster's namespace its namespace in front of that,
// also when its name is unique. For example "org-a_github" for the server
// github in org-a, so its tool create_issue is x_org-a_github_create_issue.
// A server of a platform namespace (IsPlatformNamespace) carries no
// namespace, as one of muster's namespace: the server slack in public-agents
// exposes slack_send_message as x_slack_send_message, though its key stays
// "public-agents/slack".
func MCPServerExposedPrefix(key, toolPrefix string) string {
	namespace, name := SplitMCPServerKey(key)
	prefix := toolPrefix
	if prefix == "" {
		prefix = name
	}
	if namespace == "" || IsPlatformNamespace(namespace) {
		return prefix
	}
	return namespace + "_" + prefix
}

var (
	platformNamespacesMu sync.RWMutex
	platformNamespaces   []string
)

// RegisterPlatformNamespaces records the platform namespaces of muster's
// configuration (platformNamespaces), once at start, before any server is
// registered: the exposed names of their servers carry no namespace
// (MCPServerExposedPrefix). nil records none.
func RegisterPlatformNamespaces(namespaces []string) {
	platformNamespacesMu.Lock()
	defer platformNamespacesMu.Unlock()
	platformNamespaces = slices.Clone(namespaces)
}

// IsPlatformNamespace reports whether namespace is a platform namespace of
// muster's configuration (RegisterPlatformNamespaces).
func IsPlatformNamespace(namespace string) bool {
	if namespace == "" {
		return false
	}
	platformNamespacesMu.RLock()
	defer platformNamespacesMu.RUnlock()
	return slices.Contains(platformNamespaces, namespace)
}

// PlatformNamespaces returns the platform namespaces of muster's
// configuration (RegisterPlatformNamespaces).
func PlatformNamespaces() []string {
	platformNamespacesMu.RLock()
	defer platformNamespacesMu.RUnlock()
	return slices.Clone(platformNamespaces)
}

// ValidateServerNamespace reports a server that its namespace does not
// allow. Outside muster's namespace a server gets no identity from muster: requiredAudiences,
// forwardToken, forwardIdentity, tokenExchange, family and auth.type sigv4
// are refused, so it adds no audience to any login, receives no person's
// token except through its own sign-in, signs nothing as muster and joins no
// family. principalAudience is allowed: it sends the server the token of its
// namespace's own organization principal, never a person's or muster's.
func ValidateServerNamespace(namespace, musterNamespace string, family *MCPServerFamily, auth *MCPServerAuth) error {
	if namespace == "" || namespace == musterNamespace {
		return nil
	}
	var refused []string
	if family != nil {
		refused = append(refused, "family")
	}
	if auth != nil {
		if len(auth.RequiredAudiences) > 0 {
			refused = append(refused, "auth.requiredAudiences")
		}
		if auth.ForwardToken {
			refused = append(refused, "auth.forwardToken")
		}
		if auth.ForwardIdentity {
			refused = append(refused, "auth.forwardIdentity")
		}
		if auth.TokenExchange != nil {
			refused = append(refused, "auth.tokenExchange")
		}
		if auth.Type == MCPServerAuthTypeSigV4 {
			refused = append(refused, "auth.type sigv4")
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("%w: %s %s not allowed in namespace %q; only a server in muster's namespace %q may use them",
			ErrIdentityOutsideNamespace, strings.Join(refused, ", "), isOrAre(len(refused)), namespace, musterNamespace)
	}
	return nil
}

func isOrAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// ValidateNotShadowed refuses the server named name, with toolPrefix, of
// namespace when a server among the served ones (list) can take its exposed
// names (ShadowingServer). It answers nil for a server of muster's namespace.
func ValidateNotShadowed(ctx context.Context, namespace, name, toolPrefix, musterNamespace string, list func(context.Context) ([]MCPServerInfo, error)) error {
	if namespace == "" || namespace == musterNamespace || list == nil {
		return nil
	}
	servers, err := list(ctx)
	if err != nil {
		return fmt.Errorf("list the MCPServers of muster's namespace: %w", err)
	}
	owner, ok := ShadowingServer(namespace, name, toolPrefix, musterNamespace, servers)
	if !ok {
		return nil
	}
	if IsPlatformNamespace(namespace) {
		prefix := MCPServerExposedPrefix(MCPServerKey(namespace, name, musterNamespace), toolPrefix)
		return fmt.Errorf("%w: the server %q exposes names under %q, as this server of the platform namespace %q would; it keeps them, and this server runs once it goes or its prefix changes",
			ErrShadowedServer, owner, prefix+"_", namespace)
	}
	return fmt.Errorf("%w: the server %q of muster's namespace %q exposes names under %q, which every server of namespace %q exposes its names under",
		ErrShadowedServer, owner, musterNamespace, namespace+"_", namespace)
}
