package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/lemigeo/go-socket/internal/iam"
	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/store"
)

// IAM logs players in with the access token they got from IAM (kotlin-iam)
// and makes the game a service of IAM: it checks that the player's plan
// includes the game and charges the plan's quota when the player enters one.
//
// Flow:
//
//  1. The client logs in to IAM and sends the access token in LOGIN_REQ.
//  2. The gateway asks IAM who the token belongs to (every call is checked
//     against IAM's database, so a logout or a disabled account counts at
//     once), turns the IAM account into the numeric player ID the game uses
//     (Users) and asks IAM whether the account may use the service. No plan,
//     role or seat for the service rejects the login. A used-up quota does
//     not: the player may log in but not enter a game.
//  3. The gateway keeps the newest token of each connection. The client sends
//     TOKEN_UPDATE_REQ each time IAM gives it a new one, so USER_INFO_REQ and
//     the charge below keep working after the first token has expired.
//  4. The charge is made when the player moves to the game server, that is
//     ENTER_GAME_REQ, not at login: UsageSeconds of the service are charged to
//     the player's plan before the player is attached to the game server. A
//     quota that does not allow it is answered with ERR_QUOTA_EXCEEDED and
//     retry_after_seconds (the time until it would be allowed), and the
//     player goes back to the lobby, where the player may stay. A player who
//     comes back to the room already charged for (the connection failed and
//     the player logged in again, or asks again) is not charged again: the
//     room is remembered in Redis (registry.Location.Paid).
type IAM struct {
	Client *iam.Client
	// Users maps the IAM account to the player ID. Required.
	Users store.Users
	// Service is the service code in IAM; default "GAME".
	Service string
	// UsageSeconds is what entering a game charges. 0 charges nothing.
	UsageSeconds int64
	// Timeout bounds each call to IAM; default 5 seconds.
	Timeout time.Duration
	// QuotaCacheTTL is how long the answer of the check before creating or
	// joining a room, or starting a game, is reused for the same connection,
	// so that a client that repeats those requests cannot make the gateway call
	// IAM every time. Default 3 seconds; a negative value turns the reuse off.
	// The charge at ENTER_GAME_REQ always asks IAM.
	QuotaCacheTTL time.Duration
}

func (a *IAM) quotaTTL() time.Duration {
	switch {
	case a.QuotaCacheTTL < 0:
		return 0
	case a.QuotaCacheTTL == 0:
		return 3 * time.Second
	}
	return a.QuotaCacheTTL
}

func (a *IAM) service() string {
	if a.Service == "" {
		return "GAME"
	}
	return a.Service
}

func (a *IAM) timeout() time.Duration {
	if a.Timeout <= 0 {
		return 5 * time.Second
	}
	return a.Timeout
}

// minIAMInterval is the shortest time between two IAM lookups a client can
// cause (USER_INFO_REQ, TOKEN_UPDATE_REQ), so one client cannot make the
// gateway hammer IAM.
const minIAMInterval = time.Second

// iamLogin checks the token and returns the player. Errors are ready for the client.
func (s *Server) iamLogin(c *client, req *pb.LoginReq) (string, error) {
	a := s.cfg.IAM
	ctx, cancel := context.WithTimeout(s.ctx, a.timeout())
	defer cancel()

	user, err := a.Client.Me(ctx, req.Token)
	if err != nil {
		s.log.Warn("IAM login: account lookup failed", "err", err)
		return "", iamLoginError(err)
	}
	if !user.EmailVerified {
		s.log.Warn("IAM login: email not verified", "user", user.ID)
		return "", failFatal(pb.ErrUnauthorized, "email not verified")
	}
	acc, err := a.Client.CheckAccess(ctx, req.Token, a.service(), req.OrgId, 0)
	if err != nil {
		s.log.Warn("IAM login: access check failed", "service", a.service(), "org", req.OrgId, "err", err)
		return "", iamLoginError(err)
	}
	if !acc.Allowed && accessDenied(acc.Reason) {
		s.log.Warn("IAM login: access denied", "service", a.service(), "org", req.OrgId, "reason", acc.Reason)
		return "", failFatal(pb.ErrServiceDenied, "no access to the game service: "+acc.Reason)
	}
	uid, err := a.Users.Resolve(ctx, user.ID)
	if err != nil {
		s.log.Error("cannot map the IAM account to a player", "user", user.ID, "err", err)
		return "", failFatal(pb.ErrServerUnavailable, "login unavailable")
	}
	c.iamUser, c.orgID = user.ID, req.OrgId
	c.setToken(req.Token)
	return strconv.FormatUint(uid, 10), nil
}

func iamLoginError(err error) error {
	if errors.Is(err, iam.ErrUnauthorized) {
		return failFatal(pb.ErrUnauthorized, "authentication failed")
	}
	return failFatal(pb.ErrServerUnavailable, "login server unavailable")
}

// accessDenied tells a reason that means the account has no way to use the
// service from one that is only about now (quota) or about which organization.
func accessDenied(reason string) bool {
	switch reason {
	case "", "quota_exhausted", "organization_required":
		return false
	}
	return true
}

// iamThrottled reports whether the client asked IAM too recently, and notes the time if not.
func (c *client) iamThrottled() bool {
	now := time.Now()
	if now.Sub(c.lastIAM) < minIAMInterval {
		return true
	}
	c.lastIAM = now
	return false
}

// handleTokenUpdate takes a new access token of the same account.
func (s *Server) handleTokenUpdate(c *client, req *pb.TokenUpdateReq) error {
	a := s.cfg.IAM
	if a == nil {
		return failUnknown()
	}
	if c.iamThrottled() {
		return fail(pb.ErrRateLimited, "try again in a moment")
	}
	ctx, cancel := context.WithTimeout(s.ctx, a.timeout())
	defer cancel()
	user, err := a.Client.Me(ctx, req.Token)
	switch {
	case errors.Is(err, iam.ErrUnauthorized):
		return fail(pb.ErrUnauthorized, "token rejected")
	case err != nil:
		return fail(pb.ErrServerUnavailable, "login server unavailable")
	case user.ID != c.iamUser:
		// A token of another account on this connection: not a refresh.
		s.log.Warn("token of another account", "player", c.playerID, "session", c.id)
		return failFatal(pb.ErrUnauthorized, "token belongs to another account")
	}
	c.setToken(req.Token)
	c.quotaAt = time.Time{} // the next check asks IAM with the new token
	return s.sendUserInfo(c, ctx)
}

// handleUserInfo answers with the account behind the connection and what IAM
// says about its use of the service right now. It is the way to look the
// player up again at any time: IAM answers from its database every time.
func (s *Server) handleUserInfo(c *client) error {
	a := s.cfg.IAM
	if a == nil {
		return failUnknown()
	}
	if c.iamThrottled() {
		return fail(pb.ErrRateLimited, "try again in a moment")
	}
	ctx, cancel := context.WithTimeout(s.ctx, a.timeout())
	defer cancel()
	return s.sendUserInfo(c, ctx)
}

func (s *Server) sendUserInfo(c *client, ctx context.Context) error {
	a := s.cfg.IAM
	user, err := a.Client.Me(ctx, c.iamToken)
	if err != nil {
		return iamRequestError(err)
	}
	acc, err := a.Client.CheckAccess(ctx, c.iamToken, a.service(), c.orgID, 0)
	if err != nil {
		return iamRequestError(err)
	}
	c.sendMsg(pb.MsgUserInfoRes, &pb.UserInfoRes{
		UserId:                 user.ID,
		PlayerId:               c.playerID,
		Email:                  user.Email,
		Allowed:                acc.Allowed,
		Reason:                 acc.Reason,
		HourlyRemainingSeconds: remaining(acc.HourlyRemainingSeconds),
		DailyRemainingSeconds:  remaining(acc.DailyRemainingSeconds),
	})
	return nil
}

func remaining(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

// iamRequestError turns an IAM failure of a request into a client error.
func iamRequestError(err error) error {
	var (
		quota *iam.QuotaExceededError
		big   *iam.RequestTooLargeError
		ie    *iam.Error
	)
	switch {
	case errors.Is(err, iam.ErrUnauthorized):
		return fail(pb.ErrUnauthorized, "token expired: send TOKEN_UPDATE_REQ with a new one")
	case errors.As(err, &quota):
		secs := uint32(quota.RetryAfter / time.Second)
		if quota.RetryAfter%time.Second != 0 {
			secs++
		}
		return &gwError{code: pb.ErrQuotaExceeded, msg: "the plan's " + quota.Window + " quota is used up", retry: secs}
	case errors.As(err, &big):
		return fail(pb.ErrServiceDenied, fmt.Sprintf("a game is longer than the plan's %s quota allows", big.Window))
	case errors.As(err, &ie):
		return fail(pb.ErrServiceDenied, "no access to the game service: "+ie.Code)
	}
	return fail(pb.ErrServerUnavailable, "login server unavailable")
}

// requireQuota is asked before a request that leads to a game: creating or
// joining a room, and starting its game. It asks IAM, with the cost of one
// game, whether the player's plan allows it now, so a player whose quota is
// used up stays in the lobby and never gets into a room that would turn them
// away at the game server. The charge itself is still made at ENTER_GAME_REQ.
//
// IAM's answer (yes, or no with the reason) is reused for QuotaCacheTTL, so a
// client that sends these requests in a row costs one call to IAM, not one per
// request. A failed call (expired token, IAM down) is not reused.
func (s *Server) requireQuota(c *client) error {
	a := s.cfg.IAM
	if a == nil || a.UsageSeconds <= 0 {
		return nil
	}
	ttl := a.quotaTTL()
	if ttl > 0 && !c.quotaAt.IsZero() && time.Since(c.quotaAt) < ttl {
		return c.quotaErr
	}
	ctx, cancel := context.WithTimeout(s.ctx, a.timeout())
	defer cancel()
	acc, err := a.Client.CheckAccess(ctx, c.iamToken, a.service(), c.orgID, a.UsageSeconds)
	if err != nil {
		return iamRequestError(err)
	}
	var verdict error
	if !acc.Allowed {
		switch acc.Reason {
		case "quota_exceeded", "quota_exhausted":
			var retry uint32
			if acc.RetryAfterSeconds != nil && *acc.RetryAfterSeconds > 0 {
				retry = uint32(*acc.RetryAfterSeconds)
			}
			verdict = &gwError{code: pb.ErrQuotaExceeded, msg: "the plan's quota is used up", retry: retry}
		default:
			verdict = fail(pb.ErrServiceDenied, "no access to the game service: "+acc.Reason)
		}
	}
	c.quotaAt, c.quotaErr = time.Now(), verdict
	return verdict
}

// charge takes the cost of entering a game from the player's plan. usageID is
// 0 when nothing was charged.
func (s *Server) charge(c *client) (usageID int64, err error) {
	a := s.cfg.IAM
	if a == nil || a.UsageSeconds <= 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, a.timeout())
	defer cancel()
	now := time.Now()
	key := fmt.Sprintf("enter-%s-%d", c.playerID, now.UnixNano())
	c.quotaAt = time.Time{} // the plan's numbers change with this charge
	u, err := a.Client.Consume(ctx, c.iamToken, a.service(), c.orgID, now, a.UsageSeconds, key)
	if err != nil {
		if !errors.Is(err, iam.ErrUnauthorized) && !errors.Is(err, iam.ErrUnavailable) {
			s.log.Debug("entering a game refused by IAM", "player", c.playerID, "err", err)
		} else {
			s.log.Warn("cannot charge the player", "player", c.playerID, "err", err)
		}
		return 0, iamRequestError(err)
	}
	return u.UsageID, nil
}

// refuseEntry sends a player the plan does not allow into a game back to the
// lobby: the lobby gives the seat in the room back and confirms with LEFT_RES,
// which follows the error the client gets. The game server's place for the
// player expires on its own.
func (s *Server) refuseEntry(c *client, err error) {
	var ge *gwError
	if !errors.As(err, &ge) || (ge.code != pb.ErrQuotaExceeded && ge.code != pb.ErrServiceDenied) {
		return
	}
	s.lobby.send(link.Frame{Kind: link.KindLeave, Session: c.id})
}

// refund gives the charge back when the player could not be sent to the game
// after all. It is best effort.
func (s *Server) refund(c *client, usageID int64, reason string) {
	if usageID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.IAM.timeout())
	defer cancel()
	if err := s.cfg.IAM.Client.Refund(ctx, c.token(), usageID, 0, reason); err != nil {
		s.log.Warn("cannot refund the charge", "player", c.playerID, "usage", usageID, "err", err)
	}
}
