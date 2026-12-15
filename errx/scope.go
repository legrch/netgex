package errx

// Scope binds a domain to definitions, so a module states its domain once.
// The zero Scope has no domain, and its Define panics like Define with an
// empty domain. A Scope is a value and cannot change once made.
type Scope struct {
	domain string
}

// NewScope returns a scope for domain. It panics if domain is empty.
func NewScope(domain string) Scope {
	if domain == "" {
		panic("errx: empty domain")
	}
	return Scope{domain: domain}
}

// Define declares an error in the scope's domain. It is Define with the
// domain supplied, and panics on the same arguments. A definition in another
// domain calls Define directly.
func (s Scope) Define(kind Kind, reason, message string, opts ...Option) *Def {
	return Define(kind, s.domain, reason, message, opts...)
}
