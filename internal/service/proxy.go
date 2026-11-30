package service

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"unicode"
)

// ParseProxyHosts splits a comma-separated list of exact HTTPS proxy
// authorities (host:port), trimming spaces around each entry. An empty list
// means no proxy. Empty entries, duplicates and entries that are not an exact
// hostname and port are errors, so a mistyped list stops startup instead of
// silently trusting less or more than intended.
func ParseProxyHosts(list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var hosts []string
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, errors.New("allowed proxy host list has an empty entry")
		}
		hosts = append(hosts, entry)
	}
	if err := validateProxyHosts(hosts); err != nil {
		return nil, err
	}
	return hosts, nil
}

// validateProxyHosts requires every entry to be a distinct exact hostname and
// port with no scheme, path, user info or whitespace.
func validateProxyHosts(hosts []string) error {
	seen := make(map[string]bool, len(hosts))
	for _, configured := range hosts {
		host, port, err := net.SplitHostPort(configured)
		portNumber, portErr := strconv.Atoi(port)
		if err != nil || portErr != nil || portNumber < 1 || portNumber > 65535 || host == "" || strings.ContainsAny(host, "/@?#\\") || strings.IndexFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return fmt.Errorf("allowed proxy host %q must be an exact hostname and port", configured)
		}
		if seen[configured] {
			return fmt.Errorf("allowed proxy host %q is listed more than once (duplicate)", configured)
		}
		seen[configured] = true
	}
	return nil
}

// proxyHostsMatch reports whether host is any configured proxy authority.
func proxyHostsMatch(host string, configured []string) bool {
	for _, entry := range configured {
		if proxyHostMatches(host, entry) {
			return true
		}
	}
	return false
}

// proxyHostMatches accepts the configured HTTPS authority and the browser's
// equivalent omitted default port. Other hosts and ports remain distinct.
func proxyHostMatches(host, configured string) bool {
	if configured == "" {
		return false
	}
	if host == configured {
		return true
	}
	name, port, err := net.SplitHostPort(configured)
	if err != nil || port != "443" {
		return false
	}
	if strings.Contains(name, ":") {
		name = "[" + name + "]"
	}
	return host == name
}

// canonicalHTTPSOrigin removes only the explicit HTTPS default port. It leaves
// HTTP, nondefault ports, malformed authorities and paths unchanged.
func canonicalHTTPSOrigin(origin string) string {
	if !strings.HasPrefix(origin, "https://") {
		return origin
	}
	authority := strings.TrimPrefix(origin, "https://")
	if strings.ContainsAny(authority, "/@?#\\") {
		return origin
	}
	_, port, err := net.SplitHostPort(authority)
	if err == nil && port == "443" {
		return strings.TrimSuffix(origin, ":443")
	}
	return origin
}

func originsMatch(actual, expected string) bool {
	return canonicalHTTPSOrigin(actual) == canonicalHTTPSOrigin(expected)
}
