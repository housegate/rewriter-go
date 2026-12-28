package handlers

import (
	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// RejectDeploymentIdentity refuses a dynamic-mode statement that reveals the
// shared deployment, or that could through a value the request does not
// carry, in this order:
//
//   - a call that names the physical session database, the shared user or the
//     host (engine.FirstDeploymentIdentityName);
//   - the `_database` virtual column ClickHouse 26.8 adds, which holds the
//     physical database name (engine.HasDeploymentIdentityColumn);
//   - an Identifier query parameter outside a database or table position (T2
//     refuses those): ClickHouse substitutes the identifier before analysis,
//     so `SELECT {f:Identifier}` with f = session_user calls the function
//     (measured on 26.8.37.168). The parsed tree shows only a parameter named
//     by an identifier; `{0:Identifier}` and `{a$b:Identifier}` are read from
//     the statement's tokens.
//
// ast is the parse of sql. A collector error is a refusal. It reports whether
// it refused resp; a refusal carries no rewrite maps, so nothing of a partial
// rewrite leaks, and leaves SqlAfterRewrite to the caller.
func RejectDeploymentIdentity(e engine.Engine, ast engine.AST, sql string, resp *pb.RewriteSQLResponse) bool {
	msg := engine.UnsupportedStatementMessage
	name, found, err := engine.FirstDeploymentIdentityName(e, ast, sql)
	if err == nil && found {
		msg = engine.FunctionNotAccessibleMessage(name)
	} else if err == nil {
		var column bool
		column, err = engine.HasDeploymentIdentityColumn(ast)
		if err == nil && column {
			msg = engine.ColumnNotAccessibleMessage(engine.DeploymentIdentityColumnName())
		} else if err == nil {
			var param bool
			param, err = engine.HasIdentifierParameter(ast)
			if err == nil && !param && !engine.IdentifierParameterToken(e, sql) {
				return false
			}
		}
	}
	resp.Code = pb.RewriteCode_UnsupportedStatement
	resp.Message = msg
	resp.TableRewrites = nil
	resp.DatabaseRewrites = nil
	resp.PrivilegesDeltas = nil
	return true
}
