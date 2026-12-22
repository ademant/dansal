package main

import (
	"net/url"
	"strings"
)

// wordmarkParts splits a base URL's host for the v2 wordmark (#2284):
// "https://balfolk.today" → ("balfolk", ".today"). A host without a dot is
// returned whole with an empty second part.
func wordmarkParts(baseURL string) (name, tld string) {
	host := baseURL
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		host = u.Hostname()
	}
	host = strings.TrimPrefix(host, "www.")
	if i := strings.Index(host, "."); i > 0 {
		return host[:i], host[i:]
	}
	return host, ""
}

// communityName is the footer link text for cfg.CommunityURL: the configured
// name, else the URL's host.
func communityName(cfg *Config) string {
	if cfg.CommunityName != "" {
		return cfg.CommunityName
	}
	if u, err := url.Parse(cfg.CommunityURL); err == nil && u.Host != "" {
		return strings.TrimPrefix(u.Hostname(), "www.")
	}
	return cfg.CommunityURL
}
