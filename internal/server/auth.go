package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/noosxe/runnero/internal/db"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"golang.org/x/crypto/bcrypt"
)

const (
	// SessionCookieName is the HttpOnly cookie carrying the opaque session
	// token (docs/05 §5, docs/32 §3.4).
	SessionCookieName = "session_token"

	// OpaqueTokenBytes is the entropy of a session token: 32 bytes from
	// crypto/rand, hex-encoded on the wire (docs/32 §3.2). Only its
	// SHA-256 hash is stored server-side.
	OpaqueTokenBytes = 32
)

// Auth audit action vocabulary (docs/32 §5.1). Reasons stay coarse
// ("invalid_credentials"): the historical user_not_found/invalid_password
// split is exactly what must not be distinguishable from the outside.
const (
	ActionAuthLoginSuccess         = "auth.login_success"
	ActionAuthLoginFailed          = "auth.login_failed"
	ActionAuthLogout               = "auth.logout"
	ActionAuthSessionRevoked       = "auth.session_revoked"
	ActionAuthSetupAdmin           = "auth.setup_admin"
	ActionAuthPasswordChanged      = "auth.password_changed"
	ActionAuthPasswordChangeFailed = "auth.password_change_failed"
	ActionAuthRateLimited          = "auth.rate_limited"
	ActionAuthAccessDenied         = "auth.access_denied"
)

// roleBucket classifies a Connect procedure for the fail-closed enforcement
// matrix (docs/32 §2.3, docs/35 §2.1-2.2). bucketViewer carries the
// self-service surface (rows already SQL-scoped to the calling user) and
// the read-only observability surface; see docs/35 §2.2 for the complete
// classification and its rationale.
type roleBucket int

const (
	bucketPublic roleBucket = iota
	bucketViewer
	bucketAdmin
)

// procedureRoles is the static procedure-to-role matrix — the single
// enforcement point for authentication and authorization (docs/32 §2.1,
// §2.3). Rules:
//
//   - every procedure in proto/api.proto MUST be classified exactly once;
//     the coverage test (auth_matrix_test.go) asserts this against the
//     generated protobuf file descriptor, so a new RPC cannot ship
//     unclassified;
//   - an unclassified procedure is rejected with CodeInternal at request
//     time (fail closed);
//   - bucketViewer accepts any authenticated user (admin or viewer);
//   - bucketAdmin requires the calling user to carry the admin role
//     (denials are audited - docs/32 §2.3).
var procedureRoles = map[string]roleBucket{
	// Public: bootstrap, login, and the pre-auth status probe. Public
	// procedures still upgrade their context with the user when a valid
	// session cookie is present (docs/32 §3.3).
	supervisorv1connect.AuthServiceSetupAdminProcedure:                bucketPublic,
	supervisorv1connect.AuthServiceLoginProcedure:                     bucketPublic,
	supervisorv1connect.OnboardingServiceGetOnboardingStatusProcedure: bucketPublic,
	// Passkey login (RUN-247, docs/34 section 3.9): fully anonymous —
	// bounded ceremony store + IP rate limit. No username crosses the wire
	// until the assertion identifies the user.
	supervisorv1connect.AuthServiceBeginPasskeyLoginProcedure:  bucketPublic,
	supervisorv1connect.AuthServiceFinishPasskeyLoginProcedure: bucketPublic,

	// Admin: the bootstrap admin is the only user that exists today, so
	// every remaining procedure — reads included — shares the admin bucket
	// (docs/32 §2.3).
	// Self-service surface (docs/35 §2.2): every row here is scoped to the
	// calling user in SQL (WHERE user_id = caller, docs/32 §3.5), so a
	// viewer can touch nothing but their own account.
	supervisorv1connect.AuthServiceGetSessionProcedure: bucketViewer,

	// Session control (docs/32 §3.5): the caller manages only their own
	// rows; ownership is enforced in SQL, the bucket gates the surface.
	supervisorv1connect.AuthServiceLogoutProcedure:              bucketViewer,
	supervisorv1connect.AuthServiceListSessionsProcedure:        bucketViewer,
	supervisorv1connect.AuthServiceRevokeSessionProcedure:       bucketViewer,
	supervisorv1connect.AuthServiceRevokeOtherSessionsProcedure: bucketViewer,
	// Passkey management (RUN-247, docs/34 section 3.9): session-or-401
	// like the rest of the admin surface; every statement scopes on the
	// caller's own rows.
	// Passkey self-service (docs/35 §2.5): ceremonies re-check the caller's
	// password and credential CRUD is ownership-scoped (docs/34 §6). Login
	// ceremonies above stay public; a credential proves identity, the
	// live role row proves privilege.
	supervisorv1connect.AuthServiceBeginPasskeyEnrollmentProcedure:  bucketViewer,
	supervisorv1connect.AuthServiceFinishPasskeyEnrollmentProcedure: bucketViewer,
	supervisorv1connect.AuthServiceListPasskeysProcedure:            bucketViewer,
	supervisorv1connect.AuthServiceRenamePasskeyProcedure:           bucketViewer,
	supervisorv1connect.AuthServiceDeletePasskeyProcedure:           bucketViewer,
	// Password change (docs/32 §4.4): the caller changes only their own
	// password; ownership comes from the session context.
	supervisorv1connect.AuthServiceChangePasswordProcedure:           bucketViewer,
	supervisorv1connect.OnboardingServiceCompleteOnboardingProcedure: bucketAdmin,
	supervisorv1connect.OnboardingServiceGetAppSettingsProcedure:     bucketAdmin,
	supervisorv1connect.OnboardingServiceSetAppSettingProcedure:      bucketAdmin,
	// Read-only observability (docs/35 §2.2): the reads the dashboards
	// render - fleet status, CI health, workflow output, maintenance
	// visibility.
	supervisorv1connect.PoolServiceListPoolsProcedure:                 bucketViewer,
	supervisorv1connect.PoolServiceCreatePoolProcedure:                bucketAdmin,
	supervisorv1connect.PoolServiceUpdatePoolProcedure:                bucketAdmin,
	supervisorv1connect.PoolServiceDeletePoolProcedure:                bucketAdmin,
	supervisorv1connect.PoolServiceWatchPoolsProcedure:                bucketViewer,
	supervisorv1connect.PoolServiceListRunnersProcedure:               bucketViewer,
	supervisorv1connect.PoolServiceWatchRunnersProcedure:              bucketViewer,
	supervisorv1connect.PoolServiceTerminateRunnerProcedure:           bucketAdmin,
	supervisorv1connect.PoolServiceDiscoverTargetsProcedure:           bucketAdmin,
	supervisorv1connect.AuthProfileServiceListAuthProfilesProcedure:   bucketAdmin,
	supervisorv1connect.AuthProfileServiceCreateAuthProfileProcedure:  bucketAdmin,
	supervisorv1connect.AuthProfileServiceUpdateAuthProfileProcedure:  bucketAdmin,
	supervisorv1connect.AuthProfileServiceDeleteAuthProfileProcedure:  bucketAdmin,
	supervisorv1connect.AnalyticsServiceGetJobHistoryProcedure:        bucketViewer,
	supervisorv1connect.AnalyticsServiceGetJobRecordProcedure:         bucketViewer,
	supervisorv1connect.AnalyticsServiceGetSystemStatsProcedure:       bucketViewer,
	supervisorv1connect.AnalyticsServiceWatchDashboardProcedure:       bucketViewer,
	supervisorv1connect.ImageUpdateServiceListImageUpdatesProcedure:   bucketViewer,
	supervisorv1connect.ImageUpdateServiceCheckImageUpdateProcedure:   bucketAdmin,
	supervisorv1connect.ImageUpdateServicePullImageProcedure:          bucketAdmin,
	supervisorv1connect.ImageUpdateServiceDismissImageUpdateProcedure: bucketAdmin,
	supervisorv1connect.LogServiceGetRunnerLogsProcedure:              bucketViewer,
	supervisorv1connect.LogServiceStreamRunnerLogsProcedure:           bucketViewer,
	supervisorv1connect.LogServiceListSupervisorLogsProcedure:         bucketAdmin,
	supervisorv1connect.LogServiceStreamSupervisorLogProcedure:        bucketAdmin,
	supervisorv1connect.LogServiceListRemovalRecordsProcedure:         bucketAdmin,
	supervisorv1connect.RenovateServiceGetRenovateStatusProcedure:     bucketViewer,
	supervisorv1connect.RenovateServiceTriggerRenovateRunProcedure:    bucketAdmin,
	supervisorv1connect.RenovateServiceListRenovateHistoryProcedure:   bucketViewer,

	// User management (docs/35 §2.3): definitionally admin.
	supervisorv1connect.UserServiceListUsersProcedure:       bucketAdmin,
	supervisorv1connect.UserServiceCreateUserProcedure:      bucketAdmin,
	supervisorv1connect.UserServiceSetUserRoleProcedure:     bucketAdmin,
	supervisorv1connect.UserServiceSetUserPasswordProcedure: bucketAdmin,
	supervisorv1connect.UserServiceDeleteUserProcedure:      bucketAdmin,
}

// SessionConfig carries the validated web-session knobs (docs/32 §3, §6).
type SessionConfig struct {
	// IdleTimeout is the sliding idle deadline: sessions that see no
	// activity for this long are deleted (docs/32 §3.1).
	IdleTimeout time.Duration
	// AbsoluteTimeout is the fixed lifetime cap fixed at issuance and
	// never extended; it bounds every stolen-cookie scenario.
	AbsoluteTimeout time.Duration
	// SecureMode is one of config.SecureCookieMode* (auto/always/never).
	SecureMode string
	// BcryptCost is the hashing cost for new/changed passwords (4-31).
	BcryptCost int
	// TrustedProxy enables trusting X-Forwarded-For / X-Forwarded-Proto
	// for client-IP extraction and Secure=auto detection.
	TrustedProxy bool
}

// AuthDatabase defines the database subset required by the authentication engine and interceptor.
// *db.DB satisfies this interface directly.
type AuthDatabase interface {
	CountAdminUsers(ctx context.Context) (int64, error)
	CreateAdminUser(ctx context.Context, arg db.CreateAdminUserParams) (db.AdminUser, error)
	GetAdminUserByUsername(ctx context.Context, username string) (db.AdminUser, error)
	ListAdminUsers(ctx context.Context) ([]db.AdminUser, error)
	CountAdminRoleUsers(ctx context.Context) (int64, error)
	DeleteAdminUser(ctx context.Context, id int64) error
	GetAdminUserById(ctx context.Context, id int64) (db.AdminUser, error)
	UpdateAdminPassword(ctx context.Context, arg db.UpdateAdminPasswordParams) (db.AdminUser, error)
	UpdateAdminRole(ctx context.Context, arg db.UpdateAdminRoleParams) (db.AdminUser, error)
	CreateSession(ctx context.Context, arg db.CreateSessionParams) (db.Session, error)
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (db.Session, error)
	TouchSession(ctx context.Context, arg db.TouchSessionParams) error
	DeleteSessionByTokenHash(ctx context.Context, tokenHash string) error
	ListSessionsByUserId(ctx context.Context, userID int64) ([]db.Session, error)
	DeleteSessionByIdAndUserId(ctx context.Context, arg db.DeleteSessionByIdAndUserIdParams) (int64, error)
	DeleteOtherSessionsByUserId(ctx context.Context, arg db.DeleteOtherSessionsByUserIdParams) (int64, error)
	CreateAuditLog(ctx context.Context, arg db.CreateAuditLogParams) (db.AuditLog, error)
}

type contextKey string

const (
	userContextKey contextKey = "supervisor.auth.user"
	requestInfoKey contextKey = "supervisor.request.info"
)

// UserContext carries authenticated administrator details across the request lifecycle.
type UserContext struct {
	UserID    int64
	Username  string
	Role      string
	SessionID int64
}

// WithUserContext embeds authenticated UserContext into the request context.
func WithUserContext(ctx context.Context, u *UserContext) context.Context {
	return context.WithValue(ctx, userContextKey, u)
}

// GetUserContext retrieves the authenticated UserContext from the context if present.
func GetUserContext(ctx context.Context) (*UserContext, bool) {
	u, ok := ctx.Value(userContextKey).(*UserContext)
	return u, ok
}

// requestInfo carries per-request transport facts resolved once by the
// request-info middleware (docs/32 §3.4, §4.1): the client IP (honoring
// X-Forwarded-For only behind a trusted proxy) and whether the request
// arrived over HTTPS (direct TLS or forwarded proto behind a trusted proxy).
type requestInfo struct {
	ClientIP string
	Secure   bool
}

func withRequestInfo(ctx context.Context, info *requestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey, info)
}

func requestInfoFromContext(ctx context.Context) (*requestInfo, bool) {
	info, ok := ctx.Value(requestInfoKey).(*requestInfo)
	return info, ok
}

// recordAuthAudit writes an auth decision to audit_logs with the resolved
// client IP (docs/32 §5.1). resource_type is always admin_user; resource_id
// mirrors the acting user when known. details must never carry credentials,
// tokens, or challenge bytes (asserted by the leakage tests).
func recordAuthAudit(ctx context.Context, database AuditLogDatabase, userID *int64, action, sourceIP string, details map[string]any) {
	if database == nil {
		return
	}
	var uid sql.NullInt64
	if userID != nil && *userID > 0 {
		uid = sql.NullInt64{Int64: *userID, Valid: true}
	}
	var detailsJSON sql.NullString
	if details != nil {
		if b, err := json.Marshal(details); err == nil {
			detailsJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	_, _ = database.CreateAuditLog(ctx, db.CreateAuditLogParams{
		UserID:       uid,
		Action:       action,
		ResourceType: sql.NullString{String: "admin_user", Valid: true},
		ResourceID:   uid,
		Details:      detailsJSON,
		SourceIp:     sql.NullString{String: sourceIP, Valid: sourceIP != ""},
	})
}

// authClientIP resolves the request's client IP from the request-info
// middleware for audit and rate-limit keys (docs/32 §4.1). Absent middleware
// (tests, direct service construction) yields "".
func authClientIP(ctx context.Context) string {
	if info, ok := requestInfoFromContext(ctx); ok {
		return info.ClientIP
	}
	return ""
}

// HashToken computes the deterministic SHA-256 hex string of a raw token string (OQ #11).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// GenerateOpaqueToken creates a new 32-byte crypto/rand session token,
// hex-encoded (docs/32 §3.2). The value appears only in the cookie; the
// database stores its SHA-256 hash.
func GenerateOpaqueToken() (string, error) {
	raw := make([]byte, OpaqueTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating session token: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// ExtractSessionToken extracts the session token from the HttpOnly cookie.
// The Authorization: Bearer fallback was removed with the opaque-session
// redesign: the cookie is the only credential (docs/32 §2.5).
func ExtractSessionToken(header http.Header) string {
	r := &http.Request{Header: header}
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		return cookie.Value
	}
	return ""
}

// secureForRequest resolves the cookie Secure attribute for a request
// (docs/32 §3.4): always and never pin it; auto attaches it only when the
// request arrived over HTTPS (direct TLS, or X-Forwarded-Proto: https
// behind a configured trusted proxy).
func (c SessionConfig) secureForRequest(info *requestInfo) bool {
	switch c.SecureMode {
	case "always":
		return true
	case "never":
		return false
	default: // "auto" (and any validated-config default)
		return info != nil && info.Secure
	}
}

// sessionCookie builds the session cookie (docs/32 §3.4): Path=/, HttpOnly,
// SameSite=Strict (the deliberate deviation from the guide's Lax — docs/32
// §2.2), Max-Age tracking the idle deadline so browser expiry tracks the
// server row, Secure per the resolved mode. A maxAge of 0 with an empty
// token produces the logout/deletion cookie.
func (c SessionConfig) sessionCookie(token string, maxAge int, secure bool) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	}
}

// AuthInterceptor enforces valid cookie session authentication and the role
// matrix on every procedure, unary and streaming. See handlerOptions for how
// it plugs into a handler.
type AuthInterceptor struct {
	authDB AuthDatabase
	cfg    SessionConfig
}

// authenticate validates the request's session cookie, enforces the role
// matrix, and returns the authenticated context plus an optional Set-Cookie
// value to attach to the response (sliding renewal — docs/32 §3.3).
func (a *AuthInterceptor) authenticate(ctx context.Context, header http.Header, procedure string) (context.Context, string, error) {
	bucket, classified := procedureRoles[procedure]
	if !classified {
		// Fail closed: an unclassified procedure is a build/ship bug
		// (docs/32 §2.3); the coverage test keeps this unreachable.
		return nil, "", connect.NewError(connect.CodeInternal, fmt.Errorf("procedure %q is not classified in the role matrix", procedure))
	}

	info, _ := requestInfoFromContext(ctx)
	tokenString := ExtractSessionToken(header)
	if tokenString == "" {
		if bucket == bucketPublic {
			// Public procedure without a cookie: anonymous access.
			return ctx, "", nil
		}
		return nil, "", connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized: missing session token"))
	}

	// A cookie is present: validate it (two clocks + user lookup), slide
	// the idle deadline when past the half-window, and upgrade even public
	// procedures with the authenticated context (docs/32 §3.3).
	sess, user, renewalCookie, err := a.validateSession(ctx, tokenString, info)
	if err != nil {
		if bucket == bucketPublic {
			// RUN-244 (docs/32 §3.3): a stale or invalid cookie on a public
			// procedure degrades to anonymous access instead of failing the
			// call. The anonymous surface is identical with or without the
			// cookie, so this leaks nothing — but it keeps Login (and the
			// onboarding status probe) reachable for a browser carrying a dead
			// session, which is the only self-service recovery path. Without
			// this, every RPC — including Login itself — 401s and the operator
			// must clear cookies by hand.
			return ctx, "", nil
		}
		return nil, "", err
	}

	userCtx, err := a.authorize(ctx, procedure, sess, user)
	if err != nil {
		return nil, "", err
	}
	return WithUserContext(ctx, userCtx), renewalCookie, nil
}

// authorize applies the role matrix to a live session and returns the user
// the call runs as. A refusal for the role is audited.
func (a *AuthInterceptor) authorize(ctx context.Context, procedure string, sess db.Session, user db.AdminUser) (*UserContext, error) {
	markRPCAuthenticated(ctx)

	if procedureRoles[procedure] == bucketAdmin && user.Role != RoleAdmin {
		recordAuthAudit(ctx, a.authDB, &user.ID, ActionAuthAccessDenied, authClientIP(ctx), map[string]any{
			"username":  user.Username,
			"procedure": procedure,
		})
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("admin role required"))
	}

	return &UserContext{
		UserID:    user.ID,
		Username:  user.Username,
		Role:      user.Role,
		SessionID: sess.ID,
	}, nil
}

var errSessionExpired = errors.New("unauthorized: session expired")

// readSession looks up a session and its user, checking both expiry clocks.
// It writes nothing.
func (a *AuthInterceptor) readSession(ctx context.Context, tokenHash string, now time.Time) (db.Session, db.AdminUser, error) {
	sess, err := a.authDB.GetSessionByTokenHash(ctx, tokenHash)
	if err != nil {
		return db.Session{}, db.AdminUser{}, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized: unknown session"))
	}
	if now.After(sess.AbsoluteExpiresAt) || now.After(sess.ExpiresAt) {
		return db.Session{}, db.AdminUser{}, connect.NewError(connect.CodeUnauthenticated, errSessionExpired)
	}

	user, err := a.authDB.GetAdminUserById(ctx, sess.UserID)
	if err != nil {
		return db.Session{}, db.AdminUser{}, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized: unknown user"))
	}
	return sess, user, nil
}

// validateSession resolves a session token hash to a live session and user,
// deleting rows that expired by either clock, and sliding the idle deadline
// once the session is past half of its idle window — clamped at the absolute
// cap, which is never extended (docs/32 §3.3). The returned cookie value
// (empty when no renewal happened) refreshes the browser-side Max-Age.
func (a *AuthInterceptor) validateSession(ctx context.Context, tokenString string, info *requestInfo) (db.Session, db.AdminUser, string, error) {
	now := time.Now()
	tokenHash := HashToken(tokenString)

	sess, user, err := a.readSession(ctx, tokenHash, now)
	if err != nil {
		if errors.Is(err, errSessionExpired) {
			_ = a.authDB.DeleteSessionByTokenHash(ctx, tokenHash)
		}
		return db.Session{}, db.AdminUser{}, "", err
	}

	// Sliding renewal: only slide once past half of the idle window so
	// activity does not write on every request; clamp at the absolute cap.
	setCookie := ""
	if half := a.cfg.IdleTimeout / 2; now.After(sess.ExpiresAt.Add(-half)) {
		newIdle := now.Add(a.cfg.IdleTimeout)
		if newIdle.After(sess.AbsoluteExpiresAt) {
			newIdle = sess.AbsoluteExpiresAt
		}
		if err := a.authDB.TouchSession(ctx, db.TouchSessionParams{ExpiresAt: newIdle, TokenHash: tokenHash}); err == nil {
			secure := a.cfg.secureForRequest(info)
			setCookie = a.cfg.sessionCookie(tokenString, int(a.cfg.IdleTimeout.Seconds()), secure).String()
		}
		// A failed touch leaves the session valid at its old deadline;
		// log volume aside, nothing breaks — the next request retries.
	}

	return sess, user, setCookie, nil
}

// handlerOptions checks the session and role twice (docs/05 §8): in a
// request gate, which runs once the headers are in and before the request
// message is read, and in an interceptor, which runs again before the handler.
// The gate keeps callers without access from having a message read. The
// interceptor decides what the handler runs as. The two only work together.
func (a *AuthInterceptor) handlerOptions() []connect.HandlerOption {
	return []connect.HandlerOption{
		connect.WithRequestGate(a.gate),
		connect.WithInterceptors(sessionInterceptor{auth: a}),
	}
}

type gatePassKey struct{}

// gatePass is what the gate leaves for the interceptor. It deliberately does
// not carry the user: the handler's user comes from the second check.
type gatePass struct {
	// setCookie renews the session cookie (docs/32 §3.3). A gate cannot set
	// response headers, so the interceptor does.
	setCookie string
}

// gate refuses a call that has no access before its message is read.
func (a *AuthInterceptor) gate(ctx context.Context, spec connect.Spec, _ connect.Peer, header http.Header) (context.Context, error) {
	_, setCookie, err := a.authenticate(ctx, header, spec.Procedure)
	if err != nil {
		// A refused call never reaches the interceptors, so tell the call
		// log here.
		recordRPCResult(ctx, spec.Procedure, spec.StreamType != connect.StreamTypeUnary, err)
		return nil, err
	}
	return context.WithValue(ctx, gatePassKey{}, gatePass{setCookie: setCookie}), nil
}

// recheck reads the session and role again for a call that passed the gate,
// and returns the user the handler runs as, or nil for anonymous access to a
// public procedure. It does not renew, delete or otherwise change a session.
// Anything but a public procedure fails closed.
func (a *AuthInterceptor) recheck(ctx context.Context, procedure string, header http.Header) (*UserContext, error) {
	public := isPublicProcedure(procedure)
	if _, passed := ctx.Value(gatePassKey{}).(gatePass); !passed && !public {
		return nil, connect.NewError(connect.CodeInternal, errors.New("session was not checked"))
	}

	tokenString := ExtractSessionToken(header)
	if tokenString == "" {
		if public {
			return nil, nil
		}
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized: missing session token"))
	}

	sess, user, err := a.readSession(ctx, HashToken(tokenString), time.Now())
	if err != nil {
		// The call no longer carries a valid session, so the call log
		// treats it like any other that has none.
		clearRPCAuthenticated(ctx)
		if public {
			return nil, nil
		}
		return nil, err
	}
	return a.authorize(ctx, procedure, sess, user)
}

// sessionInterceptor runs the second session check right before the handler
// and attaches the renewal cookie the gate left.
type sessionInterceptor struct{ auth *AuthInterceptor }

func (s sessionInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		user, err := s.auth.recheck(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		if user != nil {
			ctx = WithUserContext(ctx, user)
		}
		resp, err := next(ctx, req)
		if pass, ok := ctx.Value(gatePassKey{}).(gatePass); ok && pass.setCookie != "" && err == nil {
			resp.Header().Add("Set-Cookie", pass.setCookie)
		}
		return resp, err
	}
}

func (sessionInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (s sessionInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if pass, ok := ctx.Value(gatePassKey{}).(gatePass); ok && pass.setCookie != "" {
			// Response headers must be set before the handler sends;
			// streaming responses write them with the first Send.
			conn.ResponseHeader().Add("Set-Cookie", pass.setCookie)
		}
		// The handler's context is fixed before the request message is
		// read, so the user is filled in once the check has passed.
		checked := &checkedContext{Context: ctx}
		check := func() error {
			user, err := s.auth.recheck(ctx, conn.Spec().Procedure, conn.RequestHeader())
			if err != nil {
				conn.ResponseHeader().Del("Set-Cookie")
				return err
			}
			checked.user = user
			return nil
		}
		if conn.Spec().StreamType != connect.StreamTypeServer {
			// The handler reads the messages itself, so check before it.
			if err := check(); err != nil {
				return err
			}
			return next(checked, conn)
		}
		return next(checked, &checkedConn{StreamingHandlerConn: conn, check: check})
	}
}

// checkedContext answers for the user of a stream once the second check has
// named one.
type checkedContext struct {
	context.Context
	user *UserContext
}

func (c *checkedContext) Value(key any) any {
	if key == userContextKey && c.user != nil {
		return c.user
	}
	return c.Context.Value(key)
}

// checkedConn runs the check when a server stream's request has been read to
// its end, which connect-go does right before it calls the handler.
type checkedConn struct {
	connect.StreamingHandlerConn
	check   func() error
	checked bool
	err     error
}

func (c *checkedConn) Receive(msg any) error {
	err := c.StreamingHandlerConn.Receive(msg)
	if !errors.Is(err, io.EOF) {
		return err
	}
	if !c.checked {
		c.checked, c.err = true, c.check()
	}
	if c.err != nil {
		return c.err
	}
	return err
}

// isPublicProcedure reports whether the role matrix lets a procedure be
// called without a session. An unclassified procedure is not public.
func isPublicProcedure(procedure string) bool {
	bucket, classified := procedureRoles[procedure]
	return classified && bucket == bucketPublic
}

// AuthService implements supervisorv1connect.AuthServiceHandler.
type AuthService struct {
	supervisorv1connect.UnimplementedAuthServiceHandler
	db      AuthDatabase
	cfg     SessionConfig
	limiter *loginRateLimiter
	// version is the ldflags-stamped product version of the running
	// binary (RUN-250), surfaced via GetSession for the UI (RUN-251).
	version string

	// Passkey engine (RUN-247, docs/34): wa is nil unless WebAuthn is
	// configured, in which case passkeys holds the in-memory ceremony
	// store and passkeyStore the credential persistence subset. All three
	// are set together (see passkeyReady).
	wa           *webauthn.WebAuthn
	passkeys     *passkeyCeremonyStore
	passkeyStore PasskeyStore

	// dummyOnce guards the one-time generation of dummyHash, which is
	// compared against on the unknown-username path so both login failures
	// run one bcrypt comparison and the response timing cannot reveal
	// whether an account exists (docs/32 §4.3).
	dummyOnce sync.Once
	dummyHash []byte
}

// NewAuthService constructs an AuthService instance. When the database
// also implements RateLimitStore (production *db.DB does), the login rate
// limiter becomes durable: failed logins are written through and in-window
// rows are reloaded here, so a restart cannot reset a brute-force lockout
// (RUN-238, docs/32 section 4.2).
func NewAuthService(authDB AuthDatabase, cfg SessionConfig, waCfg *WebAuthnConfig, version string) *AuthService {
	var limiter *loginRateLimiter
	if store, ok := authDB.(RateLimitStore); ok {
		limiter = newDurableLoginRateLimiter(store)
		limiter.restore(time.Now())
	} else {
		limiter = newLoginRateLimiter()
	}
	s := &AuthService{
		db:      authDB,
		cfg:     cfg,
		limiter: limiter,
		version: version,
	}
	// Passkey engine (RUN-247, docs/34 section 3.5): assembled only when a
	// non-empty RP ID is configured; a construction failure (malformed
	// engine input) keeps the feature off — fail-closed, never
	// half-configured. config.Validate rejects malformed values at boot,
	// so this only trips on programmer error. passkeyReady() additionally
	// requires the persistence half (authDB.(PasskeyStore)), so a database
	// that cannot hold credentials keeps the feature off too.
	if waCfg.Enabled() {
		if wa, err := newWebAuthnEngine(waCfg); err == nil {
			s.wa = wa
			s.passkeys = newPasskeyCeremonyStore()
			if store, ok := authDB.(PasskeyStore); ok {
				s.passkeyStore = store
			}
		}
	}
	// Prewarm the equalization hash off the boot path: a cost-12 bcrypt
	// takes ~150ms normally but seconds under the race detector, and it
	// must never delay daemon startup. The login path waits on the same
	// sync.Once, so the first unknown-username login reuses the finished
	// hash or completes the prewarm itself - always the same hash.
	go s.dummyHashBytes()
	return s
}

// dummyHashBytes returns the startup-generated bcrypt hash used to equalize
// the unknown-username login path. Generation happens once (off the boot
// path, see NewAuthService); if it fails - invalid cost is rejected by
// config validation, so this is defense in depth - the fallback is a fixed
// cost-12 hash of an unguessable random value, still a valid bcrypt hash to
// compare against.
func (s *AuthService) dummyHashBytes() []byte {
	s.dummyOnce.Do(func() {
		dummyPwd, terr := GenerateOpaqueToken()
		if terr != nil {
			dummyPwd = "runnero-timing-equalizer-password"
		}
		dummy, err := bcrypt.GenerateFromPassword([]byte(dummyPwd), s.cfg.BcryptCost)
		if err != nil {
			dummy = []byte("$2a$12$C6UzMDM.H6dfI/f/IKcEeO7ZUBmSrHVpTGuBOqFvECCQ1cWRTfnU6")
		}
		s.dummyHash = dummy
	})
	return s.dummyHash
}

// secureFor resolves the request-scoped Secure attribute for cookies issued
// by this service (docs/32 §3.4).
func (s *AuthService) secureFor(ctx context.Context) bool {
	info, _ := requestInfoFromContext(ctx)
	return s.cfg.secureForRequest(info)
}

// issueSession is the single session-issuance path every login method
// converges on (docs/32 §3.2): an opaque 32-byte crypto/rand token whose
// SHA-256 hash is stored with both clock deadlines, plus the matching
// Set-Cookie header value with Max-Age tracking the idle deadline.
func (s *AuthService) issueSession(ctx context.Context, user db.AdminUser, userAgent string) (string, error) {
	tokenString, err := GenerateOpaqueToken()
	if err != nil {
		return "", err
	}

	now := time.Now()
	_, err = s.db.CreateSession(ctx, db.CreateSessionParams{
		LastSeenAt:        now,
		UserID:            user.ID,
		TokenHash:         HashToken(tokenString),
		ExpiresAt:         now.Add(s.cfg.IdleTimeout),
		AbsoluteExpiresAt: now.Add(s.cfg.AbsoluteTimeout),
		UserAgent:         userAgent,
	})
	if err != nil {
		return "", err
	}

	secure := s.secureFor(ctx)
	cookie := s.cfg.sessionCookie(tokenString, int(s.cfg.IdleTimeout.Seconds()), secure)
	return cookie.String(), nil
}

// SetupAdmin creates the initial local administrator account. Fails if an administrator already exists.
func (s *AuthService) SetupAdmin(ctx context.Context, req *connect.Request[supervisorv1.SetupAdminRequest]) (*connect.Response[supervisorv1.SetupAdminResponse], error) {
	username := strings.TrimSpace(req.Msg.Username)
	password := req.Msg.Password

	// Trim-aware username check: min_len sees the raw wire string, but the
	// account is stored with the trimmed value (password emptiness is class A).
	if username == "" {
		return nil, invalidArgument(newViolation(RuleAuthUsernameRequired, "username", "username must not be empty"))
	}

	count, err := s.db.CountAdminUsers(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("checking existing admin users: %w", err))
	}
	if count > 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("administrator already configured"))
	}

	hashBytes, err := bcrypt.GenerateFromPassword([]byte(password), s.cfg.BcryptCost)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("hashing password: %w", err))
	}

	user, err := s.db.CreateAdminUser(ctx, db.CreateAdminUserParams{
		Username:     username,
		PasswordHash: string(hashBytes),
		Role:         RoleAdmin,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("creating admin user: %w", err))
	}

	recordAuthAudit(ctx, s.db, &user.ID, ActionAuthSetupAdmin, authClientIP(ctx), map[string]any{
		"username": username,
	})

	setCookie, err := s.issueSession(ctx, user, req.Header().Get("User-Agent"))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("issuing session: %w", err))
	}

	res := connect.NewResponse(&supervisorv1.SetupAdminResponse{
		Success: true,
	})
	res.Header().Set("Set-Cookie", setCookie)
	return res, nil
}

// Login verifies credentials behind the brute-force guard and issues a
// session on success (docs/32 §4). Both failure paths (unknown user, wrong
// password) run exactly one bcrypt comparison, share the coarse
// "invalid credentials" error and audit reason, and feed the same
// username+IP rate-limit key - response shape and timing cannot reveal
// whether an account exists.
func (s *AuthService) Login(ctx context.Context, req *connect.Request[supervisorv1.LoginRequest]) (*connect.Response[supervisorv1.LoginResponse], error) {
	username := strings.TrimSpace(req.Msg.Username)
	password := req.Msg.Password

	// Trim-aware username check: min_len sees the raw wire string, but lookups
	// use the trimmed value (password emptiness is class A).
	if username == "" {
		return nil, invalidArgument(newViolation(RuleAuthUsernameRequired, "username", "username must not be empty"))
	}

	markRPCSignInAttempt(ctx)

	clientIP := authClientIP(ctx)
	key := rateLimitKey(username, clientIP)

	if retry, locked := s.limiter.retryAfter(key); locked {
		recordAuthAudit(ctx, s.db, nil, ActionAuthRateLimited, clientIP, map[string]any{
			"username":    username,
			"retry_after": int(retry.Seconds()),
		})
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("too many failed login attempts, try again in %d seconds", int(retry.Seconds())))
	}

	user, lookupErr := s.db.GetAdminUserByUsername(ctx, username)
	if lookupErr != nil {
		// Unknown username: burn one bcrypt comparison against the startup
		// dummy hash and discard the result, then take the identical
		// failure path (docs/32 §4.3).
		_ = bcrypt.CompareHashAndPassword(s.dummyHashBytes(), []byte(password))
		s.loginFailure(ctx, nil, username, clientIP)
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid username or password"))
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		s.loginFailure(ctx, &user.ID, username, clientIP)
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid username or password"))
	}

	s.limiter.reset(key)

	setCookie, err := s.issueSession(ctx, user, req.Header().Get("User-Agent"))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("issuing session: %w", err))
	}

	recordAuthAudit(ctx, s.db, &user.ID, ActionAuthLoginSuccess, clientIP, map[string]any{
		"username": user.Username,
		"method":   "password",
	})

	res := connect.NewResponse(&supervisorv1.LoginResponse{
		Success:  true,
		Username: user.Username,
	})
	res.Header().Set("Set-Cookie", setCookie)
	return res, nil
}

// loginFailure records one failed attempt in the rate limiter and the audit
// log with the coarse reason. userID stays nil for unknown usernames, which
// keeps the two paths indistinguishable in the response.
func (s *AuthService) loginFailure(ctx context.Context, userID *int64, username, clientIP string) {
	s.limiter.recordFailure(rateLimitKey(username, clientIP))
	recordAuthAudit(ctx, s.db, userID, ActionAuthLoginFailed, clientIP, map[string]any{
		"username": username,
		"reason":   "invalid_credentials",
	})
}

// ChangePassword updates the signed-in user's own password (docs/32 §4.4).
// The current password is verified with one bcrypt comparison — the row
// always exists on this session-authenticated path, so the compare itself
// equalizes timing and the §4.3 dummy hash is not needed. The 12-character
// class-C floor on the new password is enforced declaratively by the
// protovalidate interceptor. Success revokes every other session of the
// user so old devices cannot ride out the change; the current session
// survives and the caller stays signed in. No rate limiter here: the
// brute-force target of §4.2 is the unauthenticated login path.
func (s *AuthService) ChangePassword(ctx context.Context, req *connect.Request[supervisorv1.ChangePasswordRequest]) (*connect.Response[supervisorv1.ChangePasswordResponse], error) {
	user, err := userContextFromAuth(ctx)
	if err != nil {
		return nil, err
	}

	row, err := s.db.GetAdminUserById(ctx, user.UserID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to load account"))
	}

	clientIP := authClientIP(ctx)
	if err := bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(req.Msg.CurrentPassword)); err != nil {
		recordAuthAudit(ctx, s.db, &user.UserID, ActionAuthPasswordChangeFailed, clientIP, map[string]any{
			"username": user.Username,
			"reason":   "wrong_current_password",
		})
		return nil, invalidArgument(newViolation(RuleAuthPasswordCurrentMismatch, "current_password", "current password is incorrect"))
	}

	hashBytes, err := bcrypt.GenerateFromPassword([]byte(req.Msg.NewPassword), s.cfg.BcryptCost)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("hashing password: %w", err))
	}

	if _, err := s.db.UpdateAdminPassword(ctx, db.UpdateAdminPasswordParams{
		PasswordHash: string(hashBytes),
		ID:           user.UserID,
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to update password"))
	}

	// Revoke every other session; the current row (the caller) survives.
	revoked, revokeErr := s.db.DeleteOtherSessionsByUserId(ctx, db.DeleteOtherSessionsByUserIdParams{
		UserID: user.UserID,
		ID:     user.SessionID,
	})
	if revokeErr != nil {
		// Fail soft: the password IS changed; failing the RPC now would tell
		// the client it failed while it succeeded. The audit record carries
		// the truth, and §5.2 maintenance still expires stale rows.
		revoked = 0
	}

	details := map[string]any{
		"username":         user.Username,
		"revoked_sessions": revoked,
	}
	if revokeErr != nil {
		details["revoked_error"] = revokeErr.Error()
	}
	recordAuthAudit(ctx, s.db, &user.UserID, ActionAuthPasswordChanged, clientIP, details)

	return connect.NewResponse(&supervisorv1.ChangePasswordResponse{
		Success:         true,
		RevokedSessions: revoked,
	}), nil
}

// GetSession reports the authenticated session (the interceptor has already
// validated the cookie and injected the user context) plus host facts.
func (s *AuthService) GetSession(ctx context.Context, req *connect.Request[supervisorv1.GetSessionRequest]) (*connect.Response[supervisorv1.GetSessionResponse], error) {
	user, ok := GetUserContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized: missing session"))
	}

	return connect.NewResponse(&supervisorv1.GetSessionResponse{
		Username: user.Username,
		Role:     user.Role,
		IsAdmin:  user.Role == RoleAdmin, // deprecated; kept for older consumers
		HostArch: HostArch(),
		HostOs:   HostOS(),
		Version:  s.version,
	}), nil
}
