package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PrivateHost is one entry of outbound.privateHosts. A plain hostname holds
// for the servers of every namespace muster guards. An entry written as an
// object, {host, namespaces}, holds for the servers of the listed namespaces
// only: an in-cluster host listed for one namespace's connectors is then not
// reachable by the connectors that every organization writes in its own
// namespace. Some in-cluster servers check no caller and answer with their
// own backend keys.
type PrivateHost struct {
	// Host is an exact hostname or IP address: no port, no wildcard.
	Host string
	// Namespaces are the namespaces whose servers may reach Host. Empty for a
	// plain entry. An entry written as an object needs at least one.
	Namespaces []string
}

// privateHostObject is the object form of a PrivateHost.
type privateHostObject struct {
	Host       string   `yaml:"host" json:"host"`
	Namespaces []string `yaml:"namespaces" json:"namespaces"`
}

// UnmarshalYAML reads a plain hostname or an object with host and a
// non-empty namespaces list. An object without namespaces is refused, never
// read as a plain entry: that would open the host to every namespace.
func (h *PrivateHost) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		*h = PrivateHost{}
		return value.Decode(&h.Host)
	case yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			if key := value.Content[i].Value; key != "host" && key != "namespaces" {
				return fmt.Errorf("outbound.privateHosts: line %d: unknown key %q: an entry is a hostname or {host, namespaces}", value.Line, key)
			}
		}
		var object privateHostObject
		if err := value.Decode(&object); err != nil {
			return err
		}
		if len(object.Namespaces) == 0 {
			return fmt.Errorf("outbound.privateHosts: line %d: %q lists no namespaces: an entry with host and namespaces holds for those namespaces only; write the plain hostname for every namespace", value.Line, object.Host)
		}
		*h = PrivateHost(object)
		return nil
	default:
		return fmt.Errorf("outbound.privateHosts: line %d: an entry is a hostname or {host, namespaces}", value.Line)
	}
}

// MarshalYAML writes a plain entry as its hostname, so a saved configuration
// reads back with the same meaning.
func (h PrivateHost) MarshalYAML() (interface{}, error) {
	if len(h.Namespaces) == 0 {
		return h.Host, nil
	}
	return privateHostObject(h), nil
}

// MarshalJSON writes an entry in the form MarshalYAML does, so the
// configuration that core_config_get shows a person or an agent keeps a
// plain entry apart from one with namespaces.
func (h PrivateHost) MarshalJSON() ([]byte, error) {
	if len(h.Namespaces) == 0 {
		return json.Marshal(h.Host)
	}
	return json.Marshal(privateHostObject(h))
}

// Validate refuses an entry of PrivateHosts whose host is not an exact
// hostname or IP address (no port, no wildcard), or that names a namespace
// that is not a DNS label. muster refuses to start with such an entry.
func (c OutboundConfig) Validate() error {
	for i, entry := range c.PrivateHosts {
		if err := validatePrivateHostName(entry.Host); err != nil {
			return fmt.Errorf("outbound.privateHosts[%d]: %w", i, err)
		}
		for _, namespace := range entry.Namespaces {
			if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
				return fmt.Errorf("outbound.privateHosts[%d] %s: namespace %q is not a DNS label: %s", i, entry.Host, namespace, strings.Join(errs, "; "))
			}
		}
	}
	return nil
}

// validatePrivateHostName accepts an IP address, or a hostname of non-empty
// labels of letters, digits, '-' and '_', with one trailing dot allowed. It
// refuses what can never match a URL's host: a port, a wildcard, a scheme or
// path, brackets, spaces. The guard compares the URL's host with the entry
// as text, case-insensitively and without one trailing dot, so an IP address
// matches only the URLs that write it the same way.
func validatePrivateHostName(host string) error {
	if host == "" {
		return errors.New("the host is empty")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || strings.ContainsFunc(label, notHostnameRune) {
			return fmt.Errorf("%q is not an exact hostname or IP address (no port, no wildcard)", host)
		}
	}
	return nil
}

// notHostnameRune reports whether r cannot be part of a hostname's label.
func notHostnameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		return false
	}
	return true
}

// PlainPrivateHosts are the hosts of the plain entries of PrivateHosts,
// which hold for every guarded namespace.
func (c OutboundConfig) PlainPrivateHosts() []string {
	var hosts []string
	for _, entry := range c.PrivateHosts {
		if len(entry.Namespaces) == 0 {
			hosts = append(hosts, entry.Host)
		}
	}
	return hosts
}

// NamespacePrivateHosts maps each namespace that an entry of PrivateHosts
// names to the hosts listed for it, besides the plain ones.
func (c OutboundConfig) NamespacePrivateHosts() map[string][]string {
	var byNamespace map[string][]string
	for _, entry := range c.PrivateHosts {
		for _, namespace := range entry.Namespaces {
			if byNamespace == nil {
				byNamespace = map[string][]string{}
			}
			byNamespace[namespace] = append(byNamespace[namespace], entry.Host)
		}
	}
	return byNamespace
}
