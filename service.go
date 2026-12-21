package rewriter

import (
	"context"
	"strings"

	"github.com/housegate/rewriter-go/internal/engine"
	"github.com/housegate/rewriter-go/internal/nameresolve"
	"github.com/housegate/rewriter-go/internal/reverse"
	"github.com/housegate/rewriter-proto/gen/pb"
)

// Service is the stateless, process-shared entry point mirroring the
// rewriter-grpc service contract (one call = one request/response, all
// context travels in the request). Safe for concurrent use: the engine
// guards FFI calls with an RWMutex and Service holds no mutable state.
//
// Use Service when embedding the rewriter in a host that already speaks
// the proto contract (e.g. housegate's backend seam); use NativeRewriter
// for the per-connection, callback-driven shape.
//
// ctx is accepted for interface symmetry with the gRPC client but is not
// consulted mid-call: polyglot FFI calls cannot be interrupted. Calls are
// local and fast (no network), so timeouts effectively never fire.
//
// The zero value is unusable; construct via NewService.
type Service struct {
	engine engine.Engine
	// Private immutable availability only; never an active admission policy.
	measuredSnapshotProfiles map[string]string
}

// NewService loads the polyglot FFI library and returns a ready Service.
// libPath == "" falls back to polyglot's default resolution
// (POLYGLOT_SQL_FFI_PATH, then standard install locations). The Service
// owns the engine; Close releases it.
func NewService(libPath string) (*Service, error) {
	e, err := engine.NewPolyglot(libPath)
	if err != nil {
		return nil, err
	}
	return &Service{engine: e}, nil
}

// Rewrite runs the shared doRewrite pipeline with the options carried in
// the request. Rejections travel in resp.Code; a non-nil error means an
// internal failure the caller should treat as fail-open. A request that sets
// refuse_metadata_access never gets an error (rewriteRefusingMetadata).
func (s *Service) Rewrite(_ context.Context, req *pb.RewriteSQLRequest) (*pb.RewriteSQLResponse, error) {
	if req.GetRefuseMetadataAccess() {
		return rewriteRefusingMetadata(s.engine, req.GetSql(), req.GetOptions()), nil
	}
	return doRewrite(s.engine, req.GetSql(), req.GetOptions())
}

// rewriteRefusingMetadata is Rewrite under RewriteSQLRequest
// .refuse_metadata_access, mirroring rewriter-grpc's doRewrite: the
// statement is checked before every other policy, and a would-be Success is
// checked again on the rewritten SQL, so a rewrite option (a table map
// target, an injected CTE body) cannot introduce a metadata read. It fails
// closed: an engine error, which is otherwise the caller's fail-open
// channel, and rewritten SQL that does not parse are refusals. Every
// response sets metadata_access_refusal_applied.
func rewriteRefusingMetadata(e engine.Engine, sql string, opts []*pb.RewriteOption) *pb.RewriteSQLResponse {
	refuse := func() *pb.RewriteSQLResponse {
		return &pb.RewriteSQLResponse{
			Code:                         pb.RewriteCode_UnsupportedStatement,
			Message:                      engine.MetadataAccessDisabledMessage,
			SqlAfterRewrite:              sql,
			MetadataAccessRefusalApplied: true,
		}
	}
	// reads reports whether text reads metadata; parsed=false when the
	// engine cannot parse it. `CREATE TABLE … EMPTY AS SELECT …` is checked
	// without its EMPTY keyword: the engine drops that form's body on parse,
	// so the check would not see what the body reads.
	reads := func(text string) (refuse, parsed bool) {
		stripped, _, err := engine.StripCreateTableEmpty(e, text)
		if err != nil {
			return true, true
		}
		ast, err := e.ParseOne(stripped)
		if err != nil {
			return false, false
		}
		found, err := engine.ReadsMetadata(e, ast, stripped)
		return err != nil || found, true
	}
	// A statement the engine cannot parse goes through doRewrite, which
	// answers the SyntaxError, or parses a form it normalises first.
	if refused, _ := reads(sql); refused {
		return refuse()
	}
	resp, err := doRewrite(e, sql, opts)
	if err != nil {
		return refuse()
	}
	if resp.GetCode() == pb.RewriteCode_Success {
		if refused, parsed := reads(resp.GetSqlAfterRewrite()); refused || !parsed {
			return refuse()
		}
	}
	resp.MetadataAccessRefusalApplied = true
	return resp
}

// RewriteErrorMessage returns only verified inversions. Never expose a
// parser error, a partial credential, or an error for a different rewrite.
func (s *Service) RewriteErrorMessage(ctx context.Context, req *pb.RewriteErrorMessageRequest) (*pb.RewriteErrorMessageResponse, error) {
	msg := req.GetErrorMessage()
	out := &pb.RewriteErrorMessageResponse{Code: pb.RewriteCode_Success}
	if msg == "" {
		return out, nil
	}
	withhold := func(reason string) (*pb.RewriteErrorMessageResponse, error) {
		out.ErrorAfterRewrite = reverse.WithheldMessage
		out.Message = reverse.WithheldReasonMessage(reason)
		return out, nil
	}
	// Fail closed, as rewriter-grpc does: the text was produced for the
	// rewritten statement and can name physical databases, tables and remote
	// hosts, so it is returned only once inverted and free of them.
	if ctx.Err() != nil || len(req.GetRedactedLiterals()) > 0 || strings.TrimSpace(req.GetSql()) == "" ||
		(req.GetRefuseMetadataAccess() && req.ExecutedSql == nil) ||
		(req.ExecutedSql != nil && strings.TrimSpace(req.GetExecutedSql()) == "") {
		return withhold("unsafe execution context")
	}
	resp, err := s.Rewrite(ctx, &pb.RewriteSQLRequest{Sql: req.GetSql(), Options: req.GetOptions(), RefuseMetadataAccess: req.GetRefuseMetadataAccess()})
	if err != nil || resp == nil || resp.GetCode() != pb.RewriteCode_Success || ctx.Err() != nil {
		return withhold("rewrite failed")
	}
	executed := resp.GetSqlAfterRewrite()
	if req.ExecutedSql != nil && req.GetExecutedSql() != executed {
		return withhold("execution context mismatch")
	}
	inverted := reverse.Invert(msg, req.GetSql(), executed, resp.GetTableRewrites(), resp.GetDatabaseRewrites())
	identifiers, literals := nameresolve.HiddenNames(req.GetOptions())
	if reverse.MentionsHidden(inverted, identifiers, literals) {
		return withhold("physical name remained")
	}
	out.ExecutionContextApplied = req.ExecutedSql != nil
	out.ErrorAfterRewrite = inverted
	return out, nil
}

// Close releases the engine. Safe to call more than once (the engine's
// Close is idempotent). Callers must quiesce Rewrite /
// RewriteErrorMessage calls before Close: a call racing or following
// Close currently surfaces as Code=SyntaxError (the FFI client's
// "closed" error maps through the parse-error path), not as a Go error.
func (s *Service) Close() error {
	return s.engine.Close()
}
