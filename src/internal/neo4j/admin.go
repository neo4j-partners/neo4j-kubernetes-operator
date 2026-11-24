package neo4j

import (
	"context"
	"fmt"
	"strings"
)

// Server is one row from SHOW SERVERS (system DB).
type Server struct {
	Name    string
	Address string
	State   string
	// Hosting is the databases the server currently runs. Neo4j defines the Deallocated state by
	// this list — "no longer hosts any databases besides the system database" — so it is the
	// evidence a drain is over, while the State label above can lag behind it indefinitely.
	Hosting []string
}

// DatabaseTopology is the requested/current hosting topology for one database.
type DatabaseTopology struct {
	Name                 string
	Type                 string
	RequestedPrimaries   int64
	RequestedSecondaries int64
	CurrentPrimaries     int64
	CurrentSecondaries   int64
	HasTopology          bool // false for composite / null counts
}

// DatabaseState is the aggregated status of one database across its allocations (restore).
type DatabaseState struct {
	Name string
	// Online is true only when every allocation reports currentStatus=online — the
	// signal RestoreReconciler polls to declare a per-database restore Succeeded.
	Online bool
}

// Admin is the allowlisted Neo4j cluster-admin surface (ADR-007).
type Admin interface {
	ShowServers(ctx context.Context) ([]Server, error)
	ShowDatabaseTopologies(ctx context.Context) ([]DatabaseTopology, error)
	SetDatabaseTopology(ctx context.Context, name string, primaries, secondaries int64) error
	// SetDefaultAllocationNumbers sets the topology a CREATE DATABASE with no TOPOLOGY clause gets.
	SetDefaultAllocationNumbers(ctx context.Context, primaries, secondaries int64) error
	EnableServer(ctx context.Context, name, modeConstraint string) error
	DeallocateDatabases(ctx context.Context, name string) error
	DropServer(ctx context.Context, name string) error
	// ClusterStable runs the two checks Neo4j prescribes between members of a rolling upgrade:
	// every server hosting the databases asked of it, and every database on its requested status.
	// Deliberately its own call rather than extra YIELD columns on ShowServers — a column an older
	// Neo4j does not publish would fail the whole query, and formation depends on that one.
	ClusterStable(ctx context.Context) (bool, string, error)

	// Restore surface (ADR-015 seed-from-URI). seedURI is interpolated as a Cypher literal
	// (Neo4j rejects parameters inside OPTIONS), so callers MUST validate it first
	// (ValidateSeedURI). primaries==0 omits the TOPOLOGY clause (standalone).
	ShowDatabases(ctx context.Context) ([]DatabaseState, error)
	CreateDatabaseWithSeed(ctx context.Context, name, seedURI string, primaries, secondaries int64) error
	CreateOrReplaceDatabaseWithSeed(ctx context.Context, name, seedURI string, primaries, secondaries int64) error
	StopDatabase(ctx context.Context, name string) error
	StartDatabase(ctx context.Context, name string) error

	// Asset-store provisioning (BDR-015 §4, Enterprise Studio). All idempotent: CREATE … IF NOT EXISTS
	// and a repeat GRANT are no-ops, so they are safe to run every reconcile. Names and the password go
	// as Bolt parameters (no literal interpolation); role is a validated literal.
	CreateDatabaseIfNotExists(ctx context.Context, name string) error
	CreateUserIfNotExists(ctx context.Context, username, password string) error
	GrantRole(ctx context.Context, role, username string) error

	// ReloadTLS runs dbms.security.reloadTLS() (Enterprise, Neo4j 2025.03+): the member re-reads
	// its SSL material from disk and serves it on new connections without a restart. It is
	// node-local, so the operator must call it on a direct (non-routed) connection to each member.
	ReloadTLS(ctx context.Context) error

	// AlterUserPassword sets an existing user's password (admin password rotation, ADR-019). Both
	// arguments go as Bolt parameters (no literal interpolation); CHANGE NOT REQUIRED so the rotated
	// credential is immediately usable by the operator's own non-interactive session.
	AlterUserPassword(ctx context.Context, username, password string) error

	Close(ctx context.Context) error
}

// ValidateSeedURI guards the one value that must be interpolated as a Cypher literal.
// A single quote would break out of the OPTIONS { seedURI: '…' } literal, so it is refused
// outright rather than escaped (no legitimate seed URI contains one).
func ValidateSeedURI(uri string) error {
	if strings.TrimSpace(uri) == "" {
		return fmt.Errorf("seedURI is empty")
	}
	if strings.ContainsAny(uri, "'\n\r\\") {
		return fmt.Errorf("seedURI contains an illegal character (quote/backslash/newline): %q", uri)
	}
	return nil
}

// FindByAddress returns the server whose address matches (with or without :7687).
func FindByAddress(servers []Server, address string) (Server, bool) {
	want := normalizeAddress(address)
	for _, s := range servers {
		if normalizeAddress(s.Address) == want {
			return s, true
		}
	}
	return Server{}, false
}

// FindActiveByAddress prefers Enabled/Free; ignores Dropped/Deallocated identities
// left over from a prior scale-in (those cannot be ENABLE'd again).
func FindActiveByAddress(servers []Server, address string) (Server, bool) {
	want := normalizeAddress(address)
	for _, s := range servers {
		if normalizeAddress(s.Address) != want {
			continue
		}
		if IsEnabled(s.State) || IsFree(s.State) {
			return s, true
		}
	}
	return Server{}, false
}

// IsTerminalRemoval is true when the server can never be ENABLE'd again.
func IsTerminalRemoval(state string) bool {
	return IsDropped(state) || IsDeallocated(state)
}

func normalizeAddress(a string) string {
	a = strings.TrimSpace(strings.ToLower(a))
	a = strings.TrimSuffix(a, ":7687")
	return a
}

// State helpers (Neo4j SHOW SERVERS.state).
func IsEnabled(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Enabled")
}

func IsFree(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Free")
}

func IsDeallocated(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Deallocated")
}

func IsDropped(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Dropped")
}

func IsDeallocating(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Deallocating")
}

// HostsOnly reports whether s runs no database outside exempt — Neo4j's own definition of the
// Deallocated state ("no longer hosts any databases besides the system database"), read from the
// hosting list rather than from the state label, which a drained secondary can keep at
// Deallocating for good. exempt must carry the composite database names alongside system: they
// are virtual, so Neo4j lists them in hosting on every server and they never leave it.
func HostsOnly(s Server, exempt map[string]bool) bool {
	for _, db := range s.Hosting {
		if !exempt[strings.ToLower(strings.TrimSpace(db))] {
			return false
		}
	}
	return true
}

// ParseAuthSecret reads NEO4J_AUTH value "neo4j/<password>".
func ParseAuthSecret(neo4jAuth string) (user, password string, err error) {
	user, password, ok := strings.Cut(strings.TrimSpace(neo4jAuth), "/")
	if !ok || user == "" || password == "" {
		return "", "", fmt.Errorf("NEO4J_AUTH must be user/password")
	}
	return user, password, nil
}
