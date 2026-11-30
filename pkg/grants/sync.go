package grants

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	lunarwayv1alpha1 "go.lunarway.com/postgresql-controller/api/v1alpha1"
	"go.lunarway.com/postgresql-controller/pkg/postgres"
	"go.uber.org/multierr"
)

type serverIdentity struct {
	address string
	port    int
	started time.Time
}

type serverAccess struct {
	host    string
	conn    *sql.Conn
	schemas []postgres.DatabaseSchema
}

// SyncUsers reconciles the union of grants from all resources for one login.
// ConfigMap references and database discovery still use each resource's namespace.
func (g *Granter) SyncUsers(ctx context.Context, log logr.Logger, roleName string, users []lunarwayv1alpha1.PostgreSQLUser) error {
	hostAccesses, resolveErr := g.resolveUserAccesses(log, users)
	result := resolveErr
	canRevoke := resolveErr == nil
	servers := make(map[serverIdentity]*serverAccess)
	for host, accesses := range hostAccesses {
		conn, identity, closeConn, err := g.connectToServer(ctx, host)
		if err != nil {
			result = multierr.Append(result, fmt.Errorf("resolve PostgreSQL server for %q: %w", host, err))
			// This endpoint might be an alias for a reachable server. Its
			// unresolved grants must not be revoked on that server.
			canRevoke = canRevoke && len(accesses) == 0
			continue
		}
		defer closeConn()

		server := servers[identity]
		if server == nil {
			server = &serverAccess{host: host, conn: conn}
			servers[identity] = server
		}
		for _, access := range accesses {
			if !slices.Contains(server.schemas, access.Database) {
				server.schemas = append(server.schemas, access.Database)
			}
		}
	}

	for _, server := range servers {
		log := log.WithValues("host", server.host)
		if err := postgres.SyncRole(ctx, log, server.conn, roleName, g.StaticRoles, server.schemas, canRevoke); err != nil {
			result = multierr.Append(result, fmt.Errorf("sync role on %q: %w", server.host, err))
		}
	}
	return result
}

func (g *Granter) resolveUserAccesses(log logr.Logger, users []lunarwayv1alpha1.PostgreSQLUser) (HostAccess, error) {
	// Use a single instant so that identifying expired grants and resolving
	// active grants agree, including when a write window closes during a sync.
	now := g.Now()
	granter := *g
	granter.Now = func() time.Time { return now }

	hosts := make(HostAccess)
	var result error
	for _, user := range users {
		var reads []lunarwayv1alpha1.AccessSpec
		if user.Spec.Read != nil {
			reads = *user.Spec.Read
		}
		var writes []lunarwayv1alpha1.WriteAccessSpec
		if user.Spec.Write != nil {
			writes = *user.Spec.Write
		}

		deleting := !user.DeletionTimestamp.IsZero()
		if !deleting {
			accesses, err := granter.groupAccesses(log, user.Namespace, reads, writes)
			if err != nil {
				result = multierr.Append(result, fmt.Errorf("resolve grants for %s/%s: %w", user.Namespace, user.Name, err))
			}
			for host, grants := range accesses {
				hosts[host] = append(hosts[host], grants...)
			}
		}

		// Reconcile hosts that could still hold a grant after an expiry or
		// deletion, even if the desired grant set on that host is empty.
		for _, access := range slices.Concat(reads, mapToAccessSpec(writes)) {
			if !deleting && (access.Stop.IsZero() || !now.After(access.Stop.Time)) {
				continue
			}
			host, err := g.ResourceResolver(access.Host, user.Namespace)
			if err != nil {
				result = multierr.Append(result, fmt.Errorf("resolve former grant host for %s/%s: %w", user.Namespace, user.Name, err))
				continue
			}
			if _, managed := g.HostCredentials[host]; managed {
				if _, present := hosts[host]; !present {
					hosts[host] = nil
				}
			}
		}
	}
	return hosts, result
}

func (g *Granter) connectToServer(ctx context.Context, host string) (*sql.Conn, serverIdentity, func(), error) {
	credentials, ok := g.HostCredentials[host]
	if !ok {
		return nil, serverIdentity{}, nil, fmt.Errorf("host is not configured")
	}
	connectionString := postgres.ConnectionString{
		Host:     host,
		Database: "postgres",
		User:     credentials.User,
		Password: credentials.Password,
	}
	db, err := sql.Open("postgres", connectionString.Raw())
	if err != nil {
		return nil, serverIdentity{}, nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, serverIdentity{}, nil, err
	}
	closeConn := func() {
		conn.Close()
		db.Close()
	}

	// Identify servers through their live connections so DNS aliases can share
	// one grant set. Reuse the connection for the role update across failovers.
	var identity serverIdentity
	err = conn.QueryRowContext(ctx, `SELECT host(inet_server_addr()), inet_server_port(), pg_postmaster_start_time()`).
		Scan(&identity.address, &identity.port, &identity.started)
	if err != nil {
		closeConn()
		return nil, serverIdentity{}, nil, err
	}
	identity.started = identity.started.UTC()
	return conn, identity, closeConn, nil
}
