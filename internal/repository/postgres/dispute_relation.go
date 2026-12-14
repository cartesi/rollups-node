// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"regexp"
	"strconv"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The captured path excludes an optional fork or segment suffix. Check the
// full catalog path before associating a server message with a relation.
var disputeRelationPath = regexp.MustCompile(
	`"(base/[0-9]+/([0-9]+)|pg_tblspc/([0-9]+)/PG_[0-9_]+/[0-9]+/([0-9]+))(_(fsm|vm|init))?(\.[0-9]+)?"`,
)

func isDisputeRelationReadError(sqlstate string) bool {
	switch sqlstate {
	case "XX001", "XX002", "XX000", "58030", "58P01":
		return true
	default:
		return false
	}
}

func identifyDisputeRelation(ctx context.Context, reader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, cause error) error {
	var server *pgconn.PgError
	if !errors.As(cause, &server) || !isDisputeRelationReadError(server.Code) {
		return cause
	}
	match := disputeRelationPath.FindStringSubmatch(server.Message)
	if match == nil {
		return cause
	}
	path, node := match[1], match[2]
	var space uint64
	if match[3] != "" {
		var err error
		space, err = strconv.ParseUint(match[3], 10, 32)
		if err != nil {
			return cause
		}
		node = match[4]
	}
	file, err := strconv.ParseUint(node, 10, 32)
	if err != nil {
		return cause
	}
	const query = `
		SELECT pg_catalog.format('%I.%I',n.nspname,c.relname), c.relkind::text,
		       CASE WHEN h.oid IS NULL THEN '' ELSE pg_catalog.format('%I.%I',hn.nspname,h.relname) END
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		LEFT JOIN pg_catalog.pg_class h ON c.relkind='t' AND h.reltoastrelid=c.oid
		LEFT JOIN pg_catalog.pg_namespace hn ON hn.oid=h.relnamespace
		WHERE c.oid = pg_catalog.pg_filenode_relation($1::int8::oid,$2::int8::oid)
		  AND pg_catalog.pg_relation_filepath(c.oid) = $3`
	var relation repository.DisputeRelationReadError
	err = reader.QueryRow(ctx, query, space, file, path).Scan(&relation.Name, &relation.Kind, &relation.Owner)
	if err != nil {
		return cause
	}
	relation.Cause = cause
	return &relation
}
