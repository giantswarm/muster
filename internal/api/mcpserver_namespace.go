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

// ErrMCPServerSelectorUnavailable indicates discovery could not check the
// candidates of a bare server selector.
var ErrMCPServerSelectorUnavailable = errors.New("server lookup temporarily unavailable")

// ErrIdentityOutsideNamespace reports a server outside muster's namespace that
// asks muster for an identity: the person's Dex token, muster's own
// signature, a family or an audience in the login. A person's grant of a
// provider App reaches such a server only through auth.grantApp, at a URL
// the App lists.
var ErrIdentityOutsideNamespace = errors.New("an MCPServer outside muster's namespace gets no person's Dex identity and no identity of muster")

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

type exactMCPServerKeysContextKey struct{}

// ExactAuthServerArg marks a preselected key in a CLI authentication request.
const ExactAuthServerArg = "exact_server"

// WithExactMCPServerKeys marks calls whose server arguments are already keys,
// such as stored Workflow arguments and internally selected sign-in targets.
func WithExactMCPServerKeys(ctx context.Context) context.Context {
	return context.WithValue(ctx, exactMCPServerKeysContextKey{}, true)
}

// UsesExactMCPServerKeys reports whether ctx carries exact server references.
func UsesExactMCPServerKeys(ctx context.Context) bool {
	exact, _ := ctx.Value(exactMCPServerKeysContextKey{}).(bool)
	return exact
}

// ShadowingServer returns the key (MCPServerKey) of the first, by key, of
// the servers among servers that may take the exposed names of the server
// named name, with toolPrefix, in namespace. The caller refuses the server of
// namespace, whatever the order in which the two appear.
//
//   - In an organization's namespace (any namespace that is neither muster's
//     nor a platform namespace) every exposed name starts with
//     "<namespace>_" (MCPServerExposedPrefix), and a namespace name holds no
//     '_'. A server of muster's namespace can take one only when its exposed
//     prefix (its toolPrefix, else its name) or its family name is namespace
//     or starts with "<namespace>_".
//   - In a platform namespace (IsPlatformNamespace) the exposed names carry
//     the server's own prefix only, as those of muster's namespace do. A
//     server of muster's namespace takes them when its exposed prefix or
//     family name overlaps the server's prefix: equal, or one of the two is
//     the other followed by '_' and more (a tool "hub_op" of a server
//     prefixed "git" is exposed as "x_git_hub_op", the name the tool "op" of
//     a server prefixed "git_hub" gets). So does a server of another platform
//     namespace that sorts first by name, so that of two platform namespaces
//     exactly one server runs, and any server of an organization's namespace
//     whose name the server's prefix is or starts with followed by '_': the
//     organization keeps its names, and a writer of a platform namespace can
//     refuse only its own server.
func ShadowingServer(namespace, name, toolPrefix, musterNamespace string, servers []MCPServerInfo) (string, bool) {
	if namespace == "" || namespace == musterNamespace {
		return "", false
	}
	platform := IsPlatformNamespace(namespace)
	own := toolPrefix
	if own == "" {
		own = name
	}
	var shadowing []string
	for _, server := range servers {
		if takesNamesOf(server, namespace, own, platform, musterNamespace) {
			shadowing = append(shadowing, MCPServerKey(server.Namespace, server.Name, musterNamespace))
		}
	}
	if len(shadowing) == 0 {
		return "", false
	}
	sort.Strings(shadowing)
	return shadowing[0], true
}

// takesNamesOf reports whether server keeps the exposed names that a server
// of namespace with the exposed prefix own (no namespace in front) would
// share with it (ShadowingServer).
func takesNamesOf(server MCPServerInfo, namespace, own string, platform bool, musterNamespace string) bool {
	unsegmented := server.Namespace == "" || server.Namespace == musterNamespace
	switch {
	case !unsegmented && !platform:
		return false
	case !unsegmented && IsPlatformNamespace(server.Namespace):
		if server.Namespace >= namespace {
			return false
		}
	case !unsegmented:
		// An organization's server: every name of it starts with its namespace.
		return own == server.Namespace || strings.HasPrefix(own, server.Namespace+"_")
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
		if platform && prefixesOverlap(head, own) || !platform && (head == namespace || strings.HasPrefix(head, namespace+"_")) {
			return true
		}
	}
	return false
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
// allow. Outside muster's namespace a server gets no Dex identity of a person
// and no identity of muster: requiredAudiences, forwardToken,
// forwardIdentity, tokenExchange, family and auth.type sigv4 are refused, so
// it adds no audience to any login, receives no person's token except
// through its own sign-in, signs nothing as muster and joins no family
// (providerApps, which rides on forwardToken or forwardIdentity, is refused
// by the caller). principalAudience is allowed: it sends the server the token
// of its namespace's own organization principal. So is grantApp next to it:
// it sends a person who sees the server their own grant of a provider App,
// and only to a URL that App lists (GrantAppRefusal).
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
	ownerNamespace, _ := MCPServerObject(owner, musterNamespace)
	if IsPlatformNamespace(namespace) {
		prefix := MCPServerExposedPrefix(MCPServerKey(namespace, name, musterNamespace), toolPrefix)
		return fmt.Errorf("%w: the server %q of namespace %q exposes names that this server of the platform namespace %q would expose under %q; it keeps them, and this server runs once it goes or one of the two prefixes changes",
			ErrShadowedServer, owner, ownerNamespace, namespace, prefix+"_")
	}
	return fmt.Errorf("%w: the server %q of muster's namespace %q exposes names under %q, which every server of namespace %q exposes its names under",
		ErrShadowedServer, owner, ownerNamespace, namespace+"_", namespace)
}
