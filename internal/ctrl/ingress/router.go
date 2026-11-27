package ingress

import (
	"net"
	"strings"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Path types accepted in ctrlv1.IngressRule.PathType.
const (
	PathTypeExact                  = "Exact"
	PathTypePrefix                 = "Prefix"
	PathTypeImplementationSpecific = "ImplementationSpecific"
)

// Route is one compiled Ingress rule.
type Route struct {
	Ingress     backend.Key
	Host        string // lower-case; "" matches any host; "*.x" matches one label
	Path        string // normalized; "/" for an empty Prefix path
	Exact       bool
	Service     backend.Key
	ServicePort int32
}

// hostClass orders host matches: exact beats wildcard beats catch-all.
func (r *Route) hostClass(host string) int {
	switch {
	case r.Host == "":
		return 1
	case strings.HasPrefix(r.Host, "*."):
		suffix := r.Host[1:] // ".example.com"
		if strings.HasSuffix(host, suffix) && !strings.Contains(host[:len(host)-len(suffix)], ".") && len(host) > len(suffix) {
			return 2
		}
		return 0
	case r.Host == host:
		return 3
	default:
		return 0
	}
}

func (r *Route) matchPath(path string) bool {
	if r.Exact {
		return path == r.Path
	}
	if r.Path == "/" {
		return true
	}
	// Element-wise prefix match: /foo matches /foo and /foo/bar, not /foobar.
	return path == r.Path || strings.HasPrefix(path, r.Path+"/")
}

// Router matches requests to Routes following Kubernetes Ingress
// precedence: the most specific host class wins, then Exact paths beat
// Prefix paths, then the longest prefix wins.
type Router struct {
	routes []Route
}

// NewRouter compiles the rules of all Ingresses. Ingresses without a
// namespace inherit defaultNamespace; backends live in the Ingress's
// namespace.
func NewRouter(ingresses []ctrlv1.IngressConfig, defaultNamespace string) *Router {
	rt := &Router{}
	for _, ing := range ingresses {
		ns := ing.Namespace
		if ns == "" {
			ns = defaultNamespace
		}
		for _, rule := range ing.Rules {
			r := Route{
				Ingress:     backend.Key{Namespace: ns, Name: ing.Name},
				Host:        strings.ToLower(strings.TrimSuffix(rule.Host, ".")),
				Service:     backend.Key{Namespace: ns, Name: rule.ServiceName},
				ServicePort: rule.ServicePort,
				Exact:       rule.PathType == PathTypeExact,
			}
			r.Path = rule.Path
			if r.Path == "" {
				r.Path = "/"
			} else if !strings.HasPrefix(r.Path, "/") {
				r.Path = "/" + r.Path
			}
			if !r.Exact && len(r.Path) > 1 {
				if r.Path = strings.TrimRight(r.Path, "/"); r.Path == "" {
					r.Path = "/"
				}
			}
			rt.routes = append(rt.routes, r)
		}
	}
	return rt
}

// Routes returns the compiled routes.
func (rt *Router) Routes() []Route { return rt.routes }

// Match returns the best route (ties go to the first declared rule) for host (with optional port) and path.
func (rt *Router) Match(host, path string) (*Route, bool) {
	host = NormalizeHost(host)
	if path == "" {
		path = "/"
	}
	var best *Route
	bestClass, bestExact, bestLen := 0, false, -1
	for i := range rt.routes {
		r := &rt.routes[i]
		hc := r.hostClass(host)
		if hc == 0 || !r.matchPath(path) {
			continue
		}
		better := false
		switch {
		case hc != bestClass:
			better = hc > bestClass
		case r.Exact != bestExact:
			better = r.Exact
		default:
			better = len(r.Path) > bestLen
		}
		if best == nil || better {
			best, bestClass, bestExact, bestLen = r, hc, r.Exact, len(r.Path)
		}
	}
	return best, best != nil
}

// NormalizeHost lower-cases host and strips any port and trailing dot.
func NormalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
}
