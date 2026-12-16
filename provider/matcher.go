package provider

import (
	"net"
	"sort"
	"sync"
)

// concurrencyThreshold is the minimum number of IPs before spawning goroutines.
const concurrencyThreshold = 50

// providerPriority ranks providers for primary selection when an IP falls into
// several overlapping ranges. Lower is higher priority: specific services run
// on top of a hyperscaler, so they outrank the generic infrastructure provider
// that hosts them. A GitHub Actions runner living in Azure address space is
// therefore reported as githubactions first, with microsoft kept as an overlap
// rather than winning by accident of registry (file) order.
func providerPriority(name string) int {
	switch name {
	case "githubactions", "github", "githubhooks", "githubpages",
		"googlebot", "openai", "anthropic":
		return 0
	default:
		return 1
	}
}

// Matcher is a pre-loaded, optimized IP range matcher that parses all CIDRs
// upfront for fast repeated lookups.
type Matcher struct {
	entries []matcherEntry
	loaded  int // number of providers successfully loaded
}

type matcherEntry struct {
	name string
	nets []*net.IPNet
}

// NewMatcher loads all provider IP ranges from disk and pre-parses CIDR
// networks for fast lookup. Providers that fail to load are silently skipped.
func NewMatcher(dataDir string) *Matcher {
	m := &Matcher{}
	for _, p := range Registry {
		ipRange, err := Load(p.Name, dataDir)
		if err != nil {
			continue
		}

		var nets []*net.IPNet
		for _, cidr := range ipRange.IPv4 {
			_, ipNet, err := net.ParseCIDR(cidr)
			if err == nil {
				nets = append(nets, ipNet)
			}
		}
		for _, cidr := range ipRange.IPv6 {
			_, ipNet, err := net.ParseCIDR(cidr)
			if err == nil {
				nets = append(nets, ipNet)
			}
		}

		if len(nets) > 0 {
			m.entries = append(m.entries, matcherEntry{name: p.Name, nets: nets})
			m.loaded++
		}
	}
	return m
}

// Loaded returns the number of providers successfully loaded.
func (m *Matcher) Loaded() int {
	return m.loaded
}

// matchAll returns every provider whose ranges contain the IP, ordered so the
// most specific service comes first (see providerPriority), with registry order
// as a stable tiebreak. Returns nil if the IP is not matched by any provider.
func (m *Matcher) matchAll(ip string) []string {
	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return nil
	}
	var names []string
	for _, entry := range m.entries {
		for _, ipNet := range entry.nets {
			if ipNet.Contains(parsedIP) {
				names = append(names, entry.name)
				break
			}
		}
	}
	if len(names) > 1 {
		sort.SliceStable(names, func(i, j int) bool {
			return providerPriority(names[i]) < providerPriority(names[j])
		})
	}
	return names
}

// Match returns the primary provider name for the given IP (the highest-priority
// match when ranges overlap), or empty string if not found.
func (m *Matcher) Match(ip string) string {
	names := m.matchAll(ip)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// MatchResult holds the result of an IP lookup. Provider is the primary match;
// Overlaps lists any other providers whose ranges also contain the IP (e.g. the
// hyperscaler a specific service is hosted on).
type MatchResult struct {
	IP       string   `json:"ip"`
	Provider string   `json:"provider,omitempty"`
	Overlaps []string `json:"overlaps,omitempty"`
	Match    bool     `json:"match"`
}

// resultFor builds a MatchResult for a single IP, resolving overlaps.
func (m *Matcher) resultFor(ip string) MatchResult {
	names := m.matchAll(ip)
	if len(names) == 0 {
		return MatchResult{IP: ip, Match: false}
	}
	return MatchResult{IP: ip, Provider: names[0], Overlaps: names[1:], Match: true}
}

// MatchAll checks multiple IPs and returns results in order.
// Uses concurrency only when the batch is large enough to benefit.
func (m *Matcher) MatchAll(ips []string) []MatchResult {
	results := make([]MatchResult, len(ips))

	if len(ips) < concurrencyThreshold {
		// Sequential for small batches (avoids goroutine overhead)
		for i, ip := range ips {
			results[i] = m.resultFor(ip)
		}
		return results
	}

	// Concurrent for large batches
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(idx int, addr string) {
			defer wg.Done()
			results[idx] = m.resultFor(addr)
		}(i, ip)
	}
	wg.Wait()

	return results
}

// Summary returns aggregate match statistics.
func Summary(results []MatchResult) map[string]int {
	counts := make(map[string]int)
	for _, r := range results {
		if r.Match {
			counts[r.Provider]++
		} else {
			counts["unknown"]++
		}
	}
	return counts
}
