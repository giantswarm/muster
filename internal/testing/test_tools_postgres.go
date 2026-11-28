package testing

import (
	"context"
	"fmt"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// The test tools of a scenario with pre_configuration.postgres.
const (
	// TestToolQueryPostgres runs a statement in the scenario's database,
	// straight on the server (also while muster is cut off it), as the
	// superuser (role admin, the default), as the role muster's runtime
	// connects with (role muster) or as the database's owner, which muster's
	// migrations run as (role owner), and answers {rows, count, affected}.
	TestToolQueryPostgres = "test_query_postgres"
	// TestToolSetPostgresReachable closes (reachable: false) or opens
	// (reachable: true) the relay between muster and its database: muster's
	// connections break and its next connect is refused, and back.
	TestToolSetPostgresReachable = "test_set_postgres_reachable"
)

// handleQueryPostgres runs args.sql with args.params (a list, optional) in
// the scenario's database as args.role (admin, muster or owner). Several
// statements in one sql work without params; the answer is the last one's.
func (h *TestToolsHandler) handleQueryPostgres(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	sql, _ := args["sql"].(string)
	if strings.TrimSpace(sql) == "" {
		return nil, fmt.Errorf("sql argument is required")
	}
	var params []interface{}
	if raw, ok := args["params"]; ok && raw != nil {
		list, ok := raw.([]interface{})
		if !ok {
			return nil, fmt.Errorf("params must be a list, got %T", raw)
		}
		params = list
	}
	role := postgresRoleAdmin
	if raw, ok := args["role"]; ok && raw != nil {
		if role, ok = raw.(string); !ok {
			return nil, fmt.Errorf("role must be %q, %q or %q, got %v", postgresRoleAdmin, postgresRoleMuster, postgresRoleOwner, raw)
		}
	}
	return h.instanceManager.QueryPostgres(ctx, h.currentInstance.ID, role, sql, params)
}

// handleSetPostgresReachable cuts muster off its database (reachable: false)
// or reconnects it (reachable: true). Neither touches the server nor the
// other scenarios' databases. args: reachable (bool, required).
func (h *TestToolsHandler) handleSetPostgresReachable(_ context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	reachable, ok := args["reachable"].(bool)
	if !ok {
		return nil, fmt.Errorf("reachable argument (true or false) is required")
	}
	address, err := h.instanceManager.SetPostgresReachable(h.currentInstance.ID, reachable)
	if err != nil {
		return nil, err
	}
	message := "Postgres unreachable for this instance: its relay is closed"
	if reachable {
		message = "Postgres reachable again for this instance"
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: message,
		"reachable":      reachable,
		"address":        address,
	}, nil
}
