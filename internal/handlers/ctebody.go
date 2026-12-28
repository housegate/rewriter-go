package handlers

import (
	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-go/internal/nameresolve"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// parseCTEBody parses one CommonTableExprRewrite body. ok=false means the
// text is not one statement (the alias is reported as failed); a body that is
// a statement but not a query is a malformed option, answered by the caller.
func parseCTEBody(e engine.Engine, sql string) (body engine.AST, isQuery, ok bool) {
	body, err := e.ParseOne(sql)
	if err != nil || engine.CheckParsedInFull(e, sql, body) != nil {
		return nil, false, false
	}
	kind, err := engine.NodeKind(body)
	if err != nil {
		return nil, false, false
	}
	switch kind {
	case engine.NodeSelect, engine.NodeUnion, engine.NodeIntersect, engine.NodeExcept:
		return body, true, true
	}
	return body, false, true
}

// cteBodyNotQueryMessage is rewriter-grpc's text for a CommonTableExprRewrite
// body that is not a query.
func cteBodyNotQueryMessage(alias string) string {
	return "common table expression \"" + alias + "\" is not a SELECT query"
}

// rejectCTEBody applies to a CommonTableExprRewrite body the statement
// references the checks the statement itself got before and after the
// handlers: they read the statement's own text and tree, which the body is
// not part of until it is injected. The regeneration gate runs in every mode;
// the table-reference policy only in dynamic mode. A refusal is returned with
// an empty SqlAfterRewrite, so the caller's statement is echoed, never the
// body.
func rejectCTEBody(e engine.Engine, body engine.AST, sql string, opts []*pb.RewriteOption, sel nameresolve.Selection) (*pb.RewriteSQLResponse, error) {
	refused := func(resp *pb.RewriteSQLResponse) (*pb.RewriteSQLResponse, error) {
		resp.SqlAfterRewrite = ""
		return resp, nil
	}
	resp := newWriteResp(pb.StatementType_STATEMENT_TYPE_SELECT)
	if engine.CheckRegenerated(e, sql, body) != nil {
		rejectUnsupported(resp, engine.UnsupportedStatementMessage)
		return refused(resp)
	}
	if sel.Mode != nameresolve.ModeDynamic {
		return nil, nil
	}
	if presp, handled, err := PreflightTableReferences(e, body, sql, opts); err != nil {
		return nil, err
	} else if handled {
		return refused(presp)
	}
	if nameresolve.StorageIntegritySurfaceActive(sel.Dynamic) {
		// The preflight leaves these to the SI pipeline, which reads the
		// injected tree but not the body's text.
		if rejected, err := rejectUngovernedReads(e, body, sql, sel, resp); err != nil {
			return nil, err
		} else if rejected {
			return refused(resp)
		}
		if RejectSystemTablesOnSuccess(e, body, sql, sel, resp) {
			return refused(resp)
		}
	}
	if RejectDeploymentIdentity(e, body, sql, resp) {
		return refused(resp)
	}
	return nil, nil
}
