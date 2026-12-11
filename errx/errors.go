// Package errx defines transport-neutral error identities and occurrences.
package errx

// Kind classifies a failure independently of the transport.
type Kind int

const (
	Unknown Kind = iota
	Invalid
	NotFound
	Conflict
	Precondition
	Aborted
	Forbidden
	Unauthenticated
	Exhausted
	Unavailable
	Unimplemented
	Internal
)

// String returns the name of the kind for diagnostics.
func (k Kind) String() string {
	switch k {
	case Invalid:
		return "Invalid"
	case NotFound:
		return "NotFound"
	case Conflict:
		return "Conflict"
	case Precondition:
		return "Precondition"
	case Aborted:
		return "Aborted"
	case Forbidden:
		return "Forbidden"
	case Unauthenticated:
		return "Unauthenticated"
	case Exhausted:
		return "Exhausted"
	case Unavailable:
		return "Unavailable"
	case Unimplemented:
		return "Unimplemented"
	case Internal:
		return "Internal"
	default:
		return "Unknown"
	}
}
