package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/TorstenDittmann/orch/internal/config"
	"github.com/TorstenDittmann/orch/internal/security"
	"github.com/TorstenDittmann/orch/internal/store"
)

// Extra capabilities can weaken the node's isolation just as privileged mode
// can. Enforce the same administrator boundary for deploys and rollbacks.
func requireServicePrivileges(ctx context.Context, manifest *config.Manifest) error {
	application, err := requireDeployerOrAdministrator(ctx)
	if err != nil {
		return err
	}
	if application == "" {
		return nil
	}
	if names := manifest.PrivilegedServices(); len(names) != 0 {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("only administrator credentials may deploy privileged services (%s)", strings.Join(names, ", ")))
	}
	if names := manifest.CapabilityServices(); len(names) != 0 {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("only administrator credentials may deploy services with Linux capabilities (%s)", strings.Join(names, ", ")))
	}
	return nil
}

// requirePrivateNetworkChange lets only administrators turn on
// allowPrivateNetwork, which opens the node's private networks to the
// application. Deployers may keep it on once an administrator has.
func (s *service) requirePrivateNetworkChange(ctx context.Context, manifest *config.Manifest) error {
	application, err := requireDeployerOrAdministrator(ctx)
	if err != nil || application == "" || !manifest.AllowPrivateNetwork {
		return err
	}
	current, err := s.state.Application(ctx, manifest.Name)
	if err != nil && !errors.Is(err, store.ErrApplicationNotFound) {
		return connect.NewError(connect.CodeInternal, errors.New("read current application"))
	}
	var deployed config.Manifest
	if err == nil && current.DeletedAt == nil && json.Unmarshal(current.CanonicalManifest, &deployed) == nil && deployed.AllowPrivateNetwork {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, errors.New("only administrator credentials may turn on allowPrivateNetwork"))
}

// requireRouteDomains holds a deployer whose token or GitHub trust names
// domains to those domains and their subdomains. Such a deployer may not take
// the public listener either, since it answers for every hostname.
func requireRouteDomains(ctx context.Context, manifest *config.Manifest) error {
	principal, _ := ctx.Value(principalKey{}).(authenticatedPrincipal)
	if principal.application == "" || len(principal.domains) == 0 {
		return nil
	}
	allowed := strings.Join(principal.domains, ", ")
	for _, name := range slices.Sorted(maps.Keys(manifest.Services)) {
		http := manifest.Services[name].HTTP
		if http == nil {
			continue
		}
		if http.Public {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("services.%s.http: these credentials may only route %s, not the public listener", name, allowed))
		}
		domains := append([]string(nil), http.Domains...)
		for from := range http.Redirects {
			domains = append(domains, from)
		}
		for _, domain := range domains {
			if !security.DomainAllowed(domain, principal.domains) {
				return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("services.%s.http: these credentials may only route %s, not %s", name, allowed, domain))
			}
		}
	}
	return nil
}

// requireUnsharedDomains keeps a deployer without domain limits off domains
// that another application already routes, including a path on that domain
// or a name its wildcard covers: the longest path and the exact host win in
// ingress, so a new route there would take over the other application's
// traffic. Domains the application already routes stay allowed, and
// credentials with domain limits were given their domains by an
// administrator, so they may share them, as may administrators.
func (s *service) requireUnsharedDomains(ctx context.Context, manifest *config.Manifest) error {
	principal, _ := ctx.Value(principalKey{}).(authenticatedPrincipal)
	if principal.application == "" || len(principal.domains) != 0 {
		return nil
	}
	wanted := manifestRouteDomains(manifest)
	if len(wanted) == 0 {
		return nil
	}
	applications, err := s.state.Applications(ctx, false)
	if err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("read applications"))
	}
	kept := map[string]bool{}
	others := map[string]string{}
	for _, application := range applications {
		if application.DeletedAt != nil {
			continue
		}
		var deployed config.Manifest
		if json.Unmarshal(application.CanonicalManifest, &deployed) != nil {
			continue
		}
		for domain := range manifestRouteDomains(&deployed) {
			if application.Name == manifest.Name {
				kept[domain] = true
			} else if _, exists := others[domain]; !exists {
				others[domain] = application.Name
			}
		}
	}
	for _, domain := range slices.Sorted(maps.Keys(wanted)) {
		if kept[domain] {
			continue
		}
		for _, other := range slices.Sorted(maps.Keys(others)) {
			if domainsOverlap(domain, other) {
				return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is routed by application %s; only an administrator, or credentials limited to that domain with --domain, may add routes on it", domain, others[other]))
			}
		}
	}
	return nil
}

// manifestRouteDomains returns every host a manifest routes, with or
// without paths, including hosts it redirects.
func manifestRouteDomains(manifest *config.Manifest) map[string]bool {
	domains := map[string]bool{}
	for _, service := range manifest.Services {
		if service.HTTP == nil {
			continue
		}
		for _, domain := range service.HTTP.Domains {
			domains[domain] = true
		}
		for from := range service.HTTP.Redirects {
			domains[from] = true
		}
	}
	return domains
}

// domainsOverlap reports whether two route hosts can answer the same name:
// equal hosts, or a wildcard and a name one label below it.
func domainsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	covers := func(wildcard, name string) bool {
		base, ok := strings.CutPrefix(wildcard, "*.")
		if !ok || config.IsWildcardDomain(name) {
			return false
		}
		_, rest, found := strings.Cut(name, ".")
		return found && rest == base
	}
	return covers(a, b) || covers(b, a)
}
