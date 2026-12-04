// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	sdkmath "cosmossdk.io/math"
	v1base "github.com/Feryx-Official/feryxhub/v12/types/v1"
	nodetypes "github.com/Feryx-Official/feryxhub/v12/x/node/types/v3"
	sessiontypes "github.com/Feryx-Official/feryxhub/v12/x/session/types/v3"
	v2subscriptiontypes "github.com/Feryx-Official/feryxhub/v12/x/subscription/types/v2"
	subscriptiontypes "github.com/Feryx-Official/feryxhub/v12/x/subscription/types/v3"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/gin-gonic/gin"

	"github.com/Feryx-Official/dvpnd/v9/context"
	"github.com/Feryx-Official/dvpnd/v9/types"
)

// apiError carries the HTTP status and the numeric code the response envelope
// reports. Codes are the ones upstream used, so client error handling that keys
// on them keeps working.
type apiError struct {
	Status int
	Code   int
	Err    error
}

func (e *apiError) Error() string { return e.Err.Error() }

func newAPIError(status, code int, err error) *apiError {
	return &apiError{Status: status, Code: code, Err: err}
}

// replyError answers a handshake with an error. When the node itself failed
// (a 5xx) the detail is logged and the client gets a generic message: an RPC
// endpoint's error or the proxy's is the operator's business.
func replyError(ctx *context.Context, c *gin.Context, status, code int, err error) {
	if status >= http.StatusInternalServerError {
		ctx.Log().Error("Handshake failed inside the node",
			"path", types.OneLine(c.Request.URL.Path), "code", code, "error", types.OneLine(err.Error()))
		err = errors.New(types.InternalErrorMessage)
	}
	c.JSON(status, types.NewResponseError(code, err))
}

// admitRequest is a session admission that has already been authenticated:
// AccAddress is the account proven to hold the key, ID the on-chain session,
// PeerData the service-specific peer material (WireGuard public key, or proxy
// byte + UUID for V2Ray) and Request the peer request it was parsed from,
// nil from the legacy endpoint. Legacy marks a request of the legacy
// endpoint, whose signature covers the session id alone.
type admitRequest struct {
	AccAddress sdk.AccAddress
	ID         uint64
	PeerData   []byte
	Request    []byte
	Legacy     bool
}

// PeerKey is the identity the service and the local database use for the peer.
func (r admitRequest) PeerKey() string {
	return base64.StdEncoding.EncodeToString(r.PeerData)
}

// RequestSum is the SHA-256 of the peer request, nil without one.
func (r admitRequest) RequestSum() []byte {
	if r.Request == nil {
		return nil
	}
	sum := sha256.Sum256(r.Request)

	return sum[:]
}

type admitResult struct {
	Session sessiontypes.Session
	// Peer is what Service.AddPeer returned (WireGuard: assigned v4+v6), or,
	// for a client that asks again, what it returned when the session's
	// peer was admitted.
	Peer []byte
}

// sealFunc is a handshake's last step, taken under the admission lock once
// the peer and its row are in place: the reply rendered from the service's
// result and signed. When it fails, admit takes back what the handshake did,
// so no client is left with a peer it got no signed configuration for, and
// its retry starts clean.
type sealFunc func(peer []byte) *apiError

// chainQuerier is the part of the chain client admission uses; the node
// passes its *lite.Client and tests a fake.
type chainQuerier interface {
	QuerySession(id uint64) (sessiontypes.Session, error)
	QuerySubscription(id uint64) (*subscriptiontypes.Subscription, error)
	QueryAllocation(id uint64, accAddr sdk.AccAddress) (*v2subscriptiontypes.Allocation, error)
	QueryShieldedSession(id uint64) (bool, error)
}

// admission is what the chain says about a session, gathered before the
// admission lock is taken.
type admission struct {
	session        sessiontypes.Session
	subscriptionID uint64
	// remainingBytes is the cap from the session's own max_bytes; 0 is none.
	remainingBytes int64
	// alloc is the account's allocation on a plan subscription, nil
	// otherwise; its utilised bytes do not yet count what this node served.
	alloc *v2subscriptiontypes.Allocation
}

// admit checks the session on the chain, enforces the byte caps and the paid
// hours, evicts any earlier peer of the same account, adds the peer to the VPN
// service and records the session locally. It is shared by the legacy and the
// current handshake endpoints.
//
// A session the node holds already, asked for again by its own account on the
// current endpoint, is answered again (heldSession): for the same peer request
// with its peer in place, from the result its row keeps, with nothing changed;
// otherwise the peer asked for takes the place of the session's own, and the
// row moves on to it (readmit).
//
// The chain queries run first, without a lock, since they take a network
// round trip each. Everything that reads or changes the peer set and the
// session table then runs under the node's admission lock, which the jobs
// share, so concurrent handshakes cannot together exceed max_peers, give one
// session two peers or serve one key for two sessions. seal, when given,
// runs under the lock too, last.
func admit(ctx *context.Context, chain chainQuerier, req admitRequest, seal sealFunc) (*admitResult, *apiError) {
	// Cheap refusals before any chain query; checked again under the lock.
	if apiErr := checkCapacity(ctx, req); apiErr != nil {
		return nil, apiErr
	}

	a, apiErr := queryAdmission(ctx, chain, req)
	if apiErr != nil {
		return nil, apiErr
	}

	lock := ctx.Admission()
	lock.Lock()
	defer lock.Unlock()

	if apiErr = checkCapacity(ctx, req); apiErr != nil {
		return nil, apiErr
	}

	held, apiErr := heldSession(ctx, req)
	if apiErr != nil {
		return nil, apiErr
	}
	if held != nil {
		kept, err := keptAnswer(ctx, held, req)
		if err != nil {
			return nil, newAPIError(http.StatusInternalServerError, 9, err)
		}
		if kept {
			// The session's peer is in place for this very request: the
			// client asks again, its reply lost, and is answered as before.
			// This handshake added nothing, so a seal that fails takes
			// nothing back.
			if seal != nil {
				if apiErr = seal(held.Result); apiErr != nil {
					return nil, apiErr
				}
			}

			return &admitResult{Session: a.session, Peer: held.Result}, nil
		}
	}

	// One peer per account, whatever its sessions: the account's earlier
	// peers, of node and plan sessions alike, are evicted below. What they
	// moved since the last pass is stored first; it also counts against the
	// allocation. A struct condition would skip a node session's zero
	// subscription.
	var earlier []types.Session
	err := ctx.Database().Model(&types.Session{}).Where("address = ?", req.AccAddress.String()).
		Find(&earlier).Error
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 9, err)
	}
	if err = keepUsage(ctx, earlier); err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 9, err)
	}

	// A held session's row is read again, with what keepUsage stored: the
	// peer that replaces its own is counted from the totals it holds now.
	var connected bool
	if held != nil {
		if held, connected, err = reread(ctx, held); err != nil {
			return nil, newAPIError(http.StatusInternalServerError, 9, err)
		}
	}

	remainingBytes := a.remainingBytes
	if held != nil && remainingBytes > 0 {
		// The cap is what the chain holds for the session; the row may hold
		// more, moved and not yet reported, which the new peer cannot move
		// again.
		if unreported := types.AddCounters(held.Download, held.Upload) - clampInt64(a.session.TotalBytes()); unreported > 0 {
			if unreported >= remainingBytes {
				return nil, newAPIError(http.StatusBadRequest, 8,
					fmt.Errorf("session %d has used its %s bytes", req.ID, a.session.GetMaxBytes()))
			}
			remainingBytes -= unreported
		}
	}
	if a.alloc != nil {
		// Count bytes this node has already served on the same allocation
		// but not yet reported to the chain.
		var items []types.Session
		err = ctx.Database().Model(&types.Session{}).Where(&types.Session{
			Subscription: a.subscriptionID,
			Address:      req.AccAddress.String(),
		}).Find(&items).Error
		if err != nil {
			return nil, newAPIError(http.StatusInternalServerError, 8, err)
		}

		utilised := a.alloc.UtilisedBytes
		for i := 0; i < len(items); i++ {
			utilised = utilised.Add(sdkmath.NewInt(items[i].ServedBytes()))
		}
		if utilised.GTE(a.alloc.GrantedBytes) {
			return nil, newAPIError(http.StatusBadRequest, 8,
				fmt.Errorf("invalid allocation; granted bytes %s, utilised bytes %s", a.alloc.GrantedBytes, utilised))
		}

		if left := clampInt64(a.alloc.GrantedBytes.Sub(utilised)); remainingBytes == 0 || left < remainingBytes {
			remainingBytes = left
		}
	}

	// The account's earlier peers go before its new one comes.
	for i := 0; i < len(earlier); i++ {
		if err = ctx.RemovePeerIfExists(earlier[i].Key); err != nil {
			return nil, newAPIError(http.StatusInternalServerError, 9, err)
		}
	}

	peer, err := types.AddPeer(ctx.Service(), req.Request, req.PeerData)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 10, err)
	}

	if held != nil {
		return readmit(ctx, req, a, held, connected, remainingBytes, peer, seal)
	}

	// Start the reported totals from what the chain already holds: a client
	// that reconnects after a node restart keeps its session, and the chain
	// refuses any report lower than the last one (types.Session explains).
	var (
		baseDownload = clampInt64(a.session.GetDownloadBytes())
		baseUpload   = clampInt64(a.session.GetUploadBytes())
	)

	err = ctx.Database().Model(&types.Session{}).Create(&types.Session{
		ID:           req.ID,
		Subscription: a.subscriptionID,
		Key:          req.PeerKey(),
		Address:      req.AccAddress.String(),
		Available:    remainingBytes,
		Download:     baseDownload,
		Upload:       baseUpload,
		BaseDownload: baseDownload,
		BaseUpload:   baseUpload,
		BaseDuration: int64(a.session.GetDuration()),
		MaxDuration:  int64(a.session.GetMaxDuration()),
		RequestSum:   req.RequestSum(),
		Result:       peer,
	}).Error
	if err != nil {
		// A peer without its row would be served unmetered until the next
		// set_sessions pass found it; take it out again.
		if rmErr := ctx.Service().RemovePeer(req.PeerData); rmErr != nil {
			ctx.Log().Error("could not remove a peer whose session was not recorded",
				"key", types.KeyTag(req.PeerKey()), "error", rmErr)
		}

		return nil, newAPIError(http.StatusInternalServerError, 10, err)
	}
	ctx.Log().Info("Added a new peer", "key", types.KeyTag(req.PeerKey()), "count", ctx.Service().PeerCount())

	if seal != nil {
		if apiErr = seal(peer); apiErr != nil {
			takeBack(ctx, req)
			return nil, apiErr
		}
	}

	return &admitResult{Session: a.session, Peer: peer}, nil
}

// readmit moves a held session's row on to the peer this handshake added in
// place of the session's own, then seals the reply. The row stays whatever
// happens after: a seal that fails takes the new peer out again and leaves
// the session held without one, for its client to ask again.
func readmit(ctx *context.Context, req admitRequest, a *admission, held *types.Session, connected bool,
	remainingBytes int64, peer []byte, seal sealFunc) (*admitResult, *apiError) {
	held.Readmit(time.Now(), connected)

	// Every column by name: a struct update would skip a zero.
	err := ctx.Database().Model(&types.Session{}).Where(&types.Session{ID: held.ID}).Updates(
		map[string]interface{}{
			"created_at":    held.CreatedAt,
			"key":           req.PeerKey(),
			"available":     remainingBytes,
			"base_download": held.BaseDownload,
			"base_upload":   held.BaseUpload,
			"base_duration": held.BaseDuration,
			"served_before": held.ServedBefore,
			"request_sum":   req.RequestSum(),
			"result":        peer,
		},
	).Error
	if err != nil {
		// A peer without its row would be served unmetered; take it out.
		dropPeer(ctx, req)
		return nil, newAPIError(http.StatusInternalServerError, 10, err)
	}
	ctx.Log().Info("Replaced a session's peer", "key", types.KeyTag(req.PeerKey()), "count", ctx.Service().PeerCount())

	if seal != nil {
		if apiErr := seal(peer); apiErr != nil {
			dropPeer(ctx, req)
			return nil, apiErr
		}
	}

	return &admitResult{Session: a.session, Peer: peer}, nil
}

// takeBack undoes a new session's admission whose reply could not be sealed:
// its peer out, then its row. A peer that cannot be taken out keeps its row,
// so the node still meters it and the client's retry is answered from it.
func takeBack(ctx *context.Context, req admitRequest) {
	if !dropPeer(ctx, req) {
		return
	}
	err := ctx.Database().Model(&types.Session{}).Where(&types.Session{ID: req.ID}).
		Unscoped().Delete(&types.Session{}).Error
	if err != nil {
		ctx.Log().Error("could not remove a session the node gave no answer for",
			"key", types.KeyTag(req.PeerKey()), "error", err)
	}
}

// dropPeer takes the peer this handshake added out of the service again, and
// says whether it did.
func dropPeer(ctx *context.Context, req admitRequest) bool {
	if err := ctx.Service().RemovePeer(req.PeerData); err != nil {
		ctx.Log().Error("could not take out a peer the node gave no answer for",
			"key", types.KeyTag(req.PeerKey()), "error", err)
		return false
	}

	return true
}

// keepUsage stores what the connected ones among items moved since the last
// pass. It runs under the admission lock, as the usage pass does.
func keepUsage(ctx *context.Context, items []types.Session) error {
	connected := false
	for i := 0; i < len(items) && !connected; i++ {
		ok, err := ctx.HasPeer(items[i].Key)
		if err != nil {
			return err
		}
		connected = ok
	}
	if !connected {
		return nil
	}

	peers, err := ctx.Service().Peers()
	if err != nil {
		return err
	}
	byKey := make(map[string]types.Peer, len(peers))
	for _, p := range peers {
		byKey[p.Key] = p
	}
	for _, item := range items {
		if p, ok := byKey[item.Key]; ok {
			if _, err = ctx.StoreUsage(item, p); err != nil {
				return err
			}
		}
	}

	return nil
}

// checkCapacity refuses a handshake when the node is full, when it holds the
// session for another account or is asked for it again through the legacy
// endpoint (heldSession), or when it holds the key for another session. A
// session the node holds for the account is not refused as full while the
// account holds a peer: its admission takes that peer out before it adds one.
func checkCapacity(ctx *context.Context, req admitRequest) *apiError {
	row, err := sessionRow(ctx, req.ID)
	if err != nil {
		return newAPIError(http.StatusInternalServerError, 3, err)
	}
	held := row != nil && answersAgain(row, req)

	if ctx.Service().PeerCount() >= ctx.Config().QOS.MaxPeers {
		holds := false
		if held {
			if holds, err = holdsPeer(ctx, req.AccAddress); err != nil {
				return newAPIError(http.StatusInternalServerError, 3, err)
			}
		}
		if !holds {
			return newAPIError(http.StatusBadRequest, 1,
				fmt.Errorf("reached maximum peers limit %d", ctx.Config().QOS.MaxPeers))
		}
	}

	if row != nil && !held {
		return newAPIError(http.StatusConflict, 3,
			fmt.Errorf("session %d already exists in database", req.ID))
	}

	var n int64
	err = ctx.Database().Model(&types.Session{}).Where("key = ? AND id <> ?", req.PeerKey(), req.ID).Count(&n).Error
	if err != nil {
		return newAPIError(http.StatusInternalServerError, 3, err)
	}
	if n > 0 {
		return newAPIError(http.StatusConflict, 3,
			fmt.Errorf("key %s for service already exists", types.KeyTag(req.PeerKey())))
	}

	return nil
}

// answersAgain says whether the node answers a handshake for the session it
// holds in row: only one from the session's own account on the current
// endpoint. The legacy endpoint's signature covers the session id alone, so
// a replayed request could otherwise take over the session with another peer
// key.
func answersAgain(row *types.Session, req admitRequest) bool {
	return !req.Legacy && row.Address == req.AccAddress.String()
}

// heldSession returns the row of the session the request names when the node
// holds it and answers it again, nil when the node holds none; otherwise the
// refusal checkCapacity gives.
func heldSession(ctx *context.Context, req admitRequest) (*types.Session, *apiError) {
	row, err := sessionRow(ctx, req.ID)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 3, err)
	}
	if row == nil {
		return nil, nil
	}
	if !answersAgain(row, req) {
		return nil, newAPIError(http.StatusConflict, 3,
			fmt.Errorf("session %d already exists in database", req.ID))
	}

	return row, nil
}

// sessionRow reads the row of a session, nil when the node holds none.
func sessionRow(ctx *context.Context, id uint64) (*types.Session, error) {
	var rows []types.Session
	if err := ctx.Database().Model(&types.Session{}).Where(&types.Session{ID: id}).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	return &rows[0], nil
}

// holdsPeer says whether one of the account's sessions has its peer in the
// service now.
func holdsPeer(ctx *context.Context, account sdk.AccAddress) (bool, error) {
	var rows []types.Session
	if err := ctx.Database().Model(&types.Session{}).Where("address = ?", account.String()).Find(&rows).Error; err != nil {
		return false, err
	}
	for i := range rows {
		if ok, err := ctx.HasPeer(rows[i].Key); err != nil || ok {
			return ok, err
		}
	}

	return false, nil
}

// keptAnswer says whether a held session's peer is in place for this very
// request, so that the result its row keeps answers it.
func keptAnswer(ctx *context.Context, held *types.Session, req admitRequest) (bool, error) {
	if held.Key != req.PeerKey() || held.Result == nil || !bytes.Equal(held.RequestSum, req.RequestSum()) {
		return false, nil
	}

	return ctx.HasPeer(held.Key)
}

// reread reads a held session's row again and says whether its peer is
// connected.
func reread(ctx *context.Context, held *types.Session) (*types.Session, bool, error) {
	connected, err := ctx.HasPeer(held.Key)
	if err != nil {
		return nil, false, err
	}
	row, err := sessionRow(ctx, held.ID)
	if err == nil && row == nil {
		err = fmt.Errorf("session %d left the database", held.ID)
	}

	return row, connected, err
}

// queryAdmission asks the chain whether the session may be served here, and
// under which byte caps; an hourly session must have time left.
func queryAdmission(ctx *context.Context, chain chainQuerier, req admitRequest) (*admission, *apiError) {
	session, err := chain.QuerySession(req.ID)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 5, err)
	}
	if session == nil {
		return nil, newAPIError(http.StatusNotFound, 5, fmt.Errorf("session %d does not exist", req.ID))
	}
	if !session.GetStatus().Equal(v1base.StatusActive) {
		return nil, newAPIError(http.StatusNotFound, 5,
			fmt.Errorf("invalid status %s for session %d", session.GetStatus(), session.GetID()))
	}
	if session.GetAccAddress() != req.AccAddress.String() {
		return nil, newAPIError(http.StatusBadRequest, 5,
			fmt.Errorf("account address mismatch; expected %s, got %s", req.AccAddress, session.GetAccAddress()))
	}
	if session.GetNodeAddress() != ctx.Address().String() {
		return nil, newAPIError(http.StatusBadRequest, 7,
			fmt.Errorf("node address mismatch; expected %s, got %s", ctx.Address(), session.GetNodeAddress()))
	}
	if req.Legacy {
		if apiErr := refuseShielded(chain, session); apiErr != nil {
			return nil, apiErr
		}
	}

	a := &admission{session: session}

	// Every session type may carry max_bytes on the chain; plan subscription
	// sessions are additionally bounded by the account's allocation.
	if max := session.GetMaxBytes(); max.IsPositive() {
		diff := max.Sub(session.TotalBytes())
		if !diff.IsPositive() {
			return nil, newAPIError(http.StatusBadRequest, 8,
				fmt.Errorf("session %d has used its %s bytes", session.GetID(), max))
		}
		a.remainingBytes = clampInt64(diff)
	}
	// An hourly session is paid for the duration the node reports, up to the
	// hours it paid for: time served beyond them is never paid.
	if max := session.GetMaxDuration(); max > 0 && session.GetDuration() >= max {
		return nil, newAPIError(http.StatusBadRequest, 8,
			fmt.Errorf("session %d has used its %s", session.GetID(), max))
	}

	s, ok := session.(*subscriptiontypes.Session)
	if !ok {
		return a, nil
	}
	a.subscriptionID = s.SubscriptionID

	subscription, err := chain.QuerySubscription(s.SubscriptionID)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 6, err)
	}
	if subscription == nil {
		return nil, newAPIError(http.StatusNotFound, 6,
			fmt.Errorf("subscription %d does not exist", s.SubscriptionID))
	}
	if !subscription.Status.Equal(v1base.StatusActive) {
		return nil, newAPIError(http.StatusBadRequest, 6,
			fmt.Errorf("invalid status %s for subscription %d", subscription.Status, subscription.ID))
	}

	a.alloc, err = chain.QueryAllocation(subscription.ID, req.AccAddress)
	if err != nil {
		return nil, newAPIError(http.StatusInternalServerError, 8, err)
	}
	if a.alloc == nil {
		return nil, newAPIError(http.StatusNotFound, 8,
			fmt.Errorf("allocation %d/%s does not exist", subscription.ID, req.AccAddress))
	}

	return a, nil
}

// refuseShielded refuses, on the legacy endpoint, a session the shielded pool
// started, even when the operator turns that endpoint on: its signature
// covers the session id alone, so a captured request could be replayed with
// another peer key. A direct session the pool paid for carries the chain's
// mark; one the pool admitted under a subscription it sold is only in the
// pool's index, which the chain is asked for. A question the chain does not
// answer refuses the session too.
func refuseShielded(chain chainQuerier, session sessiontypes.Session) *apiError {
	refused := newAPIError(http.StatusForbidden, 5, fmt.Errorf(
		"session %d was started by the shielded pool; the node serves it only through the handshake at POST /",
		session.GetID()))

	if s, ok := session.(*nodetypes.Session); ok && s.Shielded {
		return refused
	}
	started, err := chain.QueryShieldedSession(session.GetID())
	if err != nil {
		return newAPIError(http.StatusInternalServerError, 5, err)
	}
	if started {
		return refused
	}

	return nil
}

// clampInt64 converts a chain integer to int64, saturating at MaxInt64 and
// treating a negative value as zero.
func clampInt64(v sdkmath.Int) int64 {
	if v.IsNegative() {
		return 0
	}
	if v.IsInt64() {
		return v.Int64()
	}

	return math.MaxInt64
}
