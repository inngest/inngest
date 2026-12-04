package clusternet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

// DNSResolver performs DNS A/AAAA and SRV lookups for seed discovery.
// *net.Resolver implements this interface.
type DNSResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupSRV(ctx context.Context, service, proto, addr string) (cname string, addrs []*net.SRV, err error)
}

// ResolveSeed resolves a single seed entry into one or more host:port
// addresses. Supported seed formats:
//   - Static IPv4/IPv6 host:port (e.g. "10.0.0.1:7000", "[::1]:7000")
//   - DNS A/AAAA host:port (e.g. "service.default.svc:7000")
//   - DNS SRV name via "srv://<name>", "srv+<name>", or a bare RFC 2782 name
//     starting with "_" (e.g. "_service._tcp.default.svc.cluster.local")
//
// When resolver is nil, net.DefaultResolver is used.
func ResolveSeed(ctx context.Context, resolver DNSResolver, seed string) ([]string, error) {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return nil, errors.New("clusternet: empty seed")
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	if srvName, ok := parseSRVSeed(seed); ok {
		return resolveSRVSeed(ctx, resolver, srvName)
	}

	host, port, err := net.SplitHostPort(seed)
	if err != nil {
		return nil, fmt.Errorf("clusternet: invalid seed %q: %w", seed, err)
	}
	if host == "" || port == "" {
		return nil, fmt.Errorf("clusternet: seed %q requires both host and port", seed)
	}
	if net.ParseIP(host) != nil {
		return []string{net.JoinHostPort(host, port)}, nil
	}

	ips, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("clusternet: lookup host %q: %w", host, err)
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		addr := net.JoinHostPort(ip, port)
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("clusternet: lookup host %q returned no addresses", host)
	}
	return out, nil
}

// ResolveSeeds resolves every seed in seeds and returns the deduplicated list
// of addresses in discovery order. Individual seed resolution errors are
// ignored if at least one seed yields addresses; if no addresses resolve, the
// combined error is returned.
func ResolveSeeds(ctx context.Context, resolver DNSResolver, seeds []string) ([]string, error) {
	var (
		addrs []string
		errs  []error
	)
	for _, seed := range seeds {
		found, err := ResolveSeed(ctx, resolver, seed)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, addr := range found {
			if !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}
	}
	if len(addrs) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return addrs, nil
}

func parseSRVSeed(seed string) (string, bool) {
	if rest, ok := strings.CutPrefix(seed, "srv://"); ok {
		return strings.TrimSpace(rest), true
	}
	if rest, ok := strings.CutPrefix(seed, "srv+"); ok {
		return strings.TrimSpace(rest), true
	}
	if strings.HasPrefix(seed, "_") && !strings.Contains(seed, ":") {
		return seed, true
	}
	return "", false
}

func resolveSRVSeed(ctx context.Context, resolver DNSResolver, name string) ([]string, error) {
	if name == "" {
		return nil, errors.New("clusternet: empty SRV seed name")
	}
	_, records, err := resolver.LookupSRV(ctx, "", "", name)
	if err != nil {
		return nil, fmt.Errorf("clusternet: lookup SRV %q: %w", name, err)
	}
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b *net.SRV) int {
		if a == nil && b == nil {
			return 0
		}
		if a == nil {
			return 1
		}
		if b == nil {
			return -1
		}
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Target, b.Target); c != 0 {
			return c
		}
		return cmp.Compare(a.Port, b.Port)
	})

	out := make([]string, 0, len(sorted))
	addUnique := func(addr string) {
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	for _, rec := range sorted {
		if rec == nil || rec.Port == 0 {
			continue
		}
		target := strings.TrimSuffix(strings.TrimSpace(rec.Target), ".")
		if target == "" {
			continue
		}
		portStr := strconv.Itoa(int(rec.Port))
		if net.ParseIP(target) != nil {
			addUnique(net.JoinHostPort(target, portStr))
			continue
		}
		if ips, err := resolver.LookupHost(ctx, target); err == nil && len(ips) > 0 {
			for _, ip := range ips {
				ip = strings.TrimSpace(ip)
				if ip != "" {
					addUnique(net.JoinHostPort(ip, portStr))
				}
			}
			continue
		}
		addUnique(net.JoinHostPort(target, portStr))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("clusternet: lookup SRV %q returned no targets", name)
	}
	return out, nil
}
