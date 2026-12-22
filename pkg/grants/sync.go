package grants

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	lunarwayv1alpha1 "go.lunarway.com/postgresql-controller/api/v1alpha1"
	"go.lunarway.com/postgresql-controller/pkg/kube"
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

type UserDeclaration struct {
	User       *lunarwayv1alpha1.PostgreSQLUser
	GrantHosts []string
	// GrantHostsComplete is set when the controller tracked this declaration
	// from the first grant. Older declarations may have unrecorded hosts.
	GrantHostsComplete bool
}

// SyncUsers reconciles the union of grants from all resources for one login.
// ConfigMap references and database discovery still use each resource's namespace.
// The controller records each declaration's grant hosts before applying its grants.
func (g *Granter) SyncUsers(ctx context.Context, log logr.Logger, roleName string, users []UserDeclaration, recordHosts func(*lunarwayv1alpha1.PostgreSQLUser, []string) error) error {
	hostAccesses, activeErr, cleanupErr := g.resolveUserAccesses(log, users, recordHosts)
	result := multierr.Combine(activeErr, cleanupErr)
	canRevoke := activeErr == nil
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

func (g *Granter) resolveUserAccesses(log logr.Logger, users []UserDeclaration, recordHosts func(*lunarwayv1alpha1.PostgreSQLUser, []string) error) (HostAccess, error, error) {
	// Use one instant throughout so a write window cannot move from active to
	// expired partway through collecting the desired grants.
	now := g.Now()
	granter := *g
	granter.Now = func() time.Time { return now }

	hosts := make(HostAccess)
	var activeErr, cleanupErr error
	checkAllManagedHosts := false
	for _, declaration := range users {
		user := declaration.User
		knownHosts := declaration.GrantHosts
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
				activeErr = multierr.Append(activeErr, fmt.Errorf("resolve grants for %s/%s: %w", user.Namespace, user.Name, err))
			}

			updatedHosts := slices.Clone(knownHosts)
			for host := range accesses {
				if _, managed := g.HostCredentials[host]; managed {
					updatedHosts = append(updatedHosts, host)
				}
			}
			slices.Sort(updatedHosts)
			updatedHosts = slices.Compact(updatedHosts)
			if !slices.Equal(knownHosts, updatedHosts) {
				if err := recordHosts(user, updatedHosts); err != nil {
					activeErr = multierr.Append(activeErr, fmt.Errorf("record grant hosts for %s/%s: %w", user.Namespace, user.Name, err))
					continue
				}
				knownHosts = updatedHosts
			}
			for host, grants := range accesses {
				hosts[host] = append(hosts[host], grants...)
			}
		}

		if deleting {
			for _, host := range knownHosts {
				g.addCleanupHost(hosts, host)
			}
		}
		for _, access := range slices.Concat(reads, mapToAccessSpec(writes)) {
			if !deleting && (access.Stop.IsZero() || !now.After(access.Stop.Time)) {
				continue
			}
			host, err := g.ResourceResolver(access.Host, user.Namespace)
			if kube.IsMissingReference(err) {
				if !declaration.GrantHostsComplete {
					checkAllManagedHosts = true
				}
				for _, knownHost := range knownHosts {
					g.addCleanupHost(hosts, knownHost)
				}
				log.Info("Former grant host reference is missing", "namespace", user.Namespace, "declaration", user.Name, "recordedHosts", knownHosts)
				continue
			}
			if err != nil {
				cleanupErr = multierr.Append(cleanupErr, fmt.Errorf("resolve former grant host for %s/%s: %w", user.Namespace, user.Name, err))
				continue
			}
			g.addCleanupHost(hosts, host)
		}
	}
	if checkAllManagedHosts {
		// Older declarations may have applied grants before host tracking.
		// Use the configured hosts as candidates and preserve the desired
		// grants already collected from all surviving declarations.
		log.Info("Checking configured hosts for grants from an untracked declaration")
		for host := range g.HostCredentials {
			g.addCleanupHost(hosts, host)
		}
	}
	return hosts, activeErr, cleanupErr
}

func (g *Granter) addCleanupHost(hosts HostAccess, host string) {
	if _, managed := g.HostCredentials[host]; managed {
		if _, present := hosts[host]; !present {
			hosts[host] = nil
		}
	}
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
