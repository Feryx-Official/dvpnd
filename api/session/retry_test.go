// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	v1base "github.com/Feryx-Official/feryxhub/v12/types/v1"
	nodetypes "github.com/Feryx-Official/feryxhub/v12/x/node/types/v3"
	sessiontypes "github.com/Feryx-Official/feryxhub/v12/x/session/types/v3"
	subscriptiontypes "github.com/Feryx-Official/feryxhub/v12/x/subscription/types/v3"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Feryx-Official/dvpnd/v9/context"
	"github.com/Feryx-Official/dvpnd/v9/types"
)

// numberedService is the handshake fake whose every admission returns a
// result of its own, so a test tells a kept answer from a new one. It takes
// the peer's key from the request as WireGuard does, so a request can ask
// for more than its key.
type numberedService struct {
	handshakeService
	added *atomic.Int32
}

func (s numberedService) ParsePeerRequest(raw []byte) ([]byte, error) {
	var req struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.PublicKey == "" {
		return nil, errors.New("public_key is missing")
	}

	return []byte(req.PublicKey), nil
}

func (s numberedService) AddPeer(data []byte) ([]byte, error) {
	if _, err := s.handshakeService.AddPeer(data); err != nil {
		return nil, err
	}

	return []byte("assignment-" + strconv.Itoa(int(s.added.Add(1)))), nil
}

// switchSigner signs as the node does until a test makes it fail, as a
// keyring the node cannot open does.
type switchSigner struct {
	replySigner
	fail bool
}

func (s *switchSigner) SignBytes(msg []byte) ([]byte, cryptotypes.PubKey, error) {
	if s.fail {
		return nil, nil, errors.New("the keyring is locked")
	}

	return s.replySigner.SignBytes(msg)
}

// retryRig drives whole handshakes against one node: who owns which session
// on the chain, the service's peers, the session table and the node's key.
type retryRig struct {
	ctx     *context.Context
	service *fakeService
	db      *gorm.DB
	added   *atomic.Int32
	owners  map[uint64]sdk.AccAddress
	chain   *fakeChain
	signer  *switchSigner
}

func newRetryRig(t *testing.T, maxPeers int) *retryRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ctx, service, db, _ := admissionRig(t, maxPeers)
	r := &retryRig{ctx: ctx, service: service, db: db, added: &atomic.Int32{}, owners: map[uint64]sdk.AccAddress{}}
	ctx.WithService(numberedService{handshakeService{service}, r.added})
	ctx.Config().Node.IPv4Address = "203.0.113.1"
	r.chain = &fakeChain{node: ctx.Address().String(), account: func(id uint64) string { return r.owners[id].String() }}
	r.signer = &switchSigner{replySigner: nodeSigner(t)}

	return r
}

// own makes the session the key's account's on the chain.
func (r *retryRig) own(key *secp256k1.PrivKey, id uint64) {
	r.owners[id] = sdk.AccAddress(key.PubKey().Address())
}

// reply is what a client makes of the node's answer.
type reply struct {
	status  int
	code    int    // the error's code, when refused
	payload string // the configuration's peer entry, when answered
	signed  bool   // the reply carries a signature that verifies
	header  string
}

// post sends the handshake a client makes for the session with the key's
// account, and reads the answer as a client does.
func (r *retryRig) post(t *testing.T, key *secp256k1.PrivKey, id uint64, request string) reply {
	t.Helper()
	sig, err := key.Sign(append(sdk.Uint64ToBigEndian(id), request...))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(HandshakeBody{
		Data:      base64.StdEncoding.EncodeToString([]byte(request)),
		ID:        id,
		PubKey:    pubKeyPrefix + base64.StdEncoding.EncodeToString(key.PubKey().Bytes()),
		Signature: base64.StdEncoding.EncodeToString(sig),
	})

	g := gin.New()
	g.POST("/", handshake(r.ctx, r.chain, r.signer))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))

	out := reply{status: rec.Code, header: rec.Header().Get(ReplySignatureHeader)}
	var envelope struct {
		Result HandshakeResult `json:"result"`
		Error  types.Error     `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("answer %q: %v", rec.Body, err)
	}
	if rec.Code != http.StatusOK {
		out.code = envelope.Error.Code
		return out
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Result.Data)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	out.payload = payload["peer"]
	out.signed = out.header != "" && verifyReply(t, out.header, id, []byte(request), &envelope.Result)

	return out
}

// row reads the session's row.
func (r *retryRig) row(t *testing.T, id uint64) types.Session {
	t.Helper()
	var item types.Session
	if err := r.db.Where(&types.Session{ID: id}).First(&item).Error; err != nil {
		t.Fatalf("session %d: %v", id, err)
	}

	return item
}

func peerRequest(key string) string { return `{"public_key":"` + key + `"}` }

// peers says which of the keys the service holds a peer for.
func (r *retryRig) peers(keys ...string) map[string]bool {
	held := map[string]bool{}
	for _, k := range keys {
		held[k] = r.service.HasPeer([]byte(k))
	}

	return held
}

func wantAnswer(t *testing.T, name string, got reply, payload string) {
	t.Helper()
	if got.status != http.StatusOK || !got.signed || got.payload != payload {
		t.Fatalf("%s: got %+v, want a signed answer with %q", name, got, payload)
	}
}

// TestALostReplyIsAnsweredAgain: a client whose reply was lost sends the
// same handshake again and gets the same configuration, signed again over
// its request, while the service admits nothing a second time.
//
// Rules: [SL-23].
func TestALostReplyIsAnsweredAgain(t *testing.T) {
	r := newRetryRig(t, 50)
	key := secp256k1.GenPrivKey()
	r.own(key, 7)

	wantAnswer(t, "first", r.post(t, key, 7, peerRequest("one")), "assignment-1")
	for i := 0; i < 3; i++ {
		wantAnswer(t, "again", r.post(t, key, 7, peerRequest("one")), "assignment-1")
	}
	if r.added.Load() != 1 || !r.service.HasPeer([]byte("one")) || rows(t, r.db) != 1 {
		t.Fatalf("admitted %d times, peer %v, rows %d; want one admission, its peer and its row",
			r.added.Load(), r.service.HasPeer([]byte("one")), rows(t, r.db))
	}
	sum := sha256.Sum256([]byte(peerRequest("one")))
	if item := r.row(t, 7); string(item.Result) != "assignment-1" || !bytes.Equal(item.RequestSum, sum[:]) {
		t.Fatalf("the row keeps %q for request %x", item.Result, item.RequestSum)
	}
}

// TestAReconnectReplacesOnlyTheSessionsPeer: the session's own account comes
// back with a new key, or with the same key asking for more, and its peer is
// replaced; another account's peer stays, and the session's row moves on to
// the peer that replaced its own.
//
// Rules: [SL-23].
func TestAReconnectReplacesOnlyTheSessionsPeer(t *testing.T) {
	r := newRetryRig(t, 50)
	mine, theirs := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	r.own(mine, 7)
	r.own(theirs, 9)

	wantAnswer(t, "first", r.post(t, mine, 7, peerRequest("one")), "assignment-1")
	wantAnswer(t, "another account", r.post(t, theirs, 9, peerRequest("theirs")), "assignment-2")
	wantAnswer(t, "a new key", r.post(t, mine, 7, peerRequest("two")), "assignment-3")
	if held := r.peers("one", "two", "theirs"); held["one"] || !held["two"] || !held["theirs"] {
		t.Fatalf("after a new key: %v; want the session's earlier peer gone and the others there", held)
	}
	wantAnswer(t, "the new key again", r.post(t, mine, 7, peerRequest("two")), "assignment-3")

	more := `{"public_key":"two","tier":3}`
	wantAnswer(t, "the same key asking for more", r.post(t, mine, 7, more), "assignment-4")
	sum := sha256.Sum256([]byte(more))
	item := r.row(t, 7)
	if item.Key != base64.StdEncoding.EncodeToString([]byte("two")) || string(item.Result) != "assignment-4" ||
		!bytes.Equal(item.RequestSum, sum[:]) {
		t.Fatalf("the row holds key %s, result %q, request %x", item.Key, item.Result, item.RequestSum)
	}
	if rows(t, r.db) != 2 || r.service.PeerCount() != 2 {
		t.Fatalf("%d rows and %d peers; want the two sessions'", rows(t, r.db), r.service.PeerCount())
	}
}

// TestAHeldSessionIsAnsweredOnlyForItsAccount: another account's handshake
// for a session the node holds, and a key another session holds, are
// refused with 409 and change nothing.
//
// Rules: [SL-23], [SL-4].
func TestAHeldSessionIsAnsweredOnlyForItsAccount(t *testing.T) {
	r := newRetryRig(t, 50)
	mine, theirs := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	r.own(mine, 7)
	r.own(mine, 8)

	wantAnswer(t, "first", r.post(t, mine, 7, peerRequest("one")), "assignment-1")
	if got := r.post(t, theirs, 7, peerRequest("two")); got.status != http.StatusConflict || got.code != 3 {
		t.Fatalf("another account's handshake for the session: %+v, want 409", got)
	}
	if got := r.post(t, mine, 8, peerRequest("one")); got.status != http.StatusConflict || got.code != 3 {
		t.Fatalf("another session with the key the session holds: %+v, want 409", got)
	}
	if held := r.peers("one", "two"); !held["one"] || held["two"] || r.added.Load() != 1 || rows(t, r.db) != 1 {
		t.Fatalf("after the refusals: %v, %d admissions, %d rows", held, r.added.Load(), rows(t, r.db))
	}
}

// TestAHeldSessionIsNotRefusedAsFull: at a full node a session whose account
// holds a peer is answered again and reconnects, since its admission takes
// that peer out first; another account is refused as full, and so is the
// session once its account holds no peer.
//
// Rules: [SL-23], [SL-4].
func TestAHeldSessionIsNotRefusedAsFull(t *testing.T) {
	r := newRetryRig(t, 1)
	mine, theirs := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	r.own(mine, 7)
	r.own(theirs, 9)

	wantAnswer(t, "first", r.post(t, mine, 7, peerRequest("one")), "assignment-1")
	wantAnswer(t, "again at a full node", r.post(t, mine, 7, peerRequest("one")), "assignment-1")
	wantAnswer(t, "a new key at a full node", r.post(t, mine, 7, peerRequest("two")), "assignment-2")
	if got := r.post(t, theirs, 9, peerRequest("theirs")); got.status != http.StatusBadRequest || got.code != 1 {
		t.Fatalf("another account at a full node: %+v, want refused as full", got)
	}

	// The usage pass took the session's peer out; another account took the
	// place.
	if err := r.service.RemovePeer([]byte("two")); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, "the other account", r.post(t, theirs, 9, peerRequest("theirs")), "assignment-3")
	if got := r.post(t, mine, 7, peerRequest("two")); got.status != http.StatusBadRequest || got.code != 1 {
		t.Fatalf("a held session whose account holds no peer, at a full node: %+v, want refused as full", got)
	}
	if r.service.PeerCount() != 1 {
		t.Fatalf("%d peers at a node of one", r.service.PeerCount())
	}
}

// TestTheLegacyEndpointDoesNotAnswerAHeldSessionAgain: its signature covers
// the session id alone, so a session the node holds is refused there with
// 409 whatever key comes, and its peer stays.
//
// Rules: [SL-23].
func TestTheLegacyEndpointDoesNotAnswerAHeldSessionAgain(t *testing.T) {
	ctx, service, _, account := admissionRig(t, 50)
	chain := &fakeChain{node: ctx.Address().String(), account: func(uint64) string { return account.String() }}
	first, second := randomBytes(t, 32), randomBytes(t, 32)

	if _, apiErr := admit(ctx, chain, admitRequest{AccAddress: account, ID: 7, PeerData: first, Legacy: true}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	for _, data := range [][]byte{first, second} {
		_, apiErr := admit(ctx, chain, admitRequest{AccAddress: account, ID: 7, PeerData: data, Legacy: true}, nil)
		if apiErr == nil || apiErr.Status != http.StatusConflict {
			t.Fatalf("the legacy endpoint asked again: %v, want 409", apiErr)
		}
	}
	if !service.HasPeer(first) || service.HasPeer(second) {
		t.Fatal("the legacy endpoint changed a held session's peer")
	}
}

// TestAReplacedPeerIsCountedFromWhatTheRowHeld: the service counts a peer
// that replaced the session's own from zero, so the row's totals go on from
// what it held, the allocation still counts what the earlier peer served,
// and a session's byte cap leaves the new peer only what the earlier one
// did not move.
//
// Rules: [SL-23], [SL-2], [SL-7].
func TestAReplacedPeerIsCountedFromWhatTheRowHeld(t *testing.T) {
	ctx, service, db, account := admissionRig(t, 50)
	node, acct := ctx.Address().String(), account.String()
	plan := &scriptChain{
		subscription: &subscriptiontypes.Subscription{ID: 5, Status: v1base.StatusActive},
		allocation:   allocation(400, 0),
		session:      planSession(baseSession(7, acct, node), 5),
	}
	first, second, third := randomBytes(t, 32), randomBytes(t, 32), randomBytes(t, 32)
	moved := func(peer []byte, upload, download int64) {
		service.mu.Lock()
		service.counters[base64.StdEncoding.EncodeToString(peer)] = types.Peer{Upload: upload, Download: download}
		service.mu.Unlock()
	}

	if _, apiErr := admit(ctx, plan, admitRequest{AccAddress: account, ID: 7, PeerData: first, Request: []byte("1")}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	moved(first, 100, 200)
	if _, apiErr := admit(ctx, plan, admitRequest{AccAddress: account, ID: 7, PeerData: second, Request: []byte("2")}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	var item types.Session
	if err := db.Where(&types.Session{ID: 7}).First(&item).Error; err != nil {
		t.Fatal(err)
	}
	if item.Upload != 100 || item.Download != 200 || item.BaseUpload != 100 || item.BaseDownload != 200 ||
		item.ServedBefore != 300 || item.Available != 100 {
		t.Fatalf("after the reconnect: %+v; want the totals kept as the new peer's base, 300 served, 100 left", item)
	}

	// Another session on the allocation: the reconnected peer's usage is
	// stored on top of what the row held, and the allocation counts both
	// peers' 350 bytes.
	moved(second, 30, 20)
	plan.session = planSession(baseSession(8, acct, node), 5)
	if _, apiErr := admit(ctx, plan, admitRequest{AccAddress: account, ID: 8, PeerData: third, Request: []byte("3")}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	if err := db.Where(&types.Session{ID: 7}).First(&item).Error; err != nil {
		t.Fatal(err)
	}
	if item.Upload != 130 || item.Download != 220 {
		t.Fatalf("the reconnected session's totals: upload %d download %d, want 130 and 220", item.Upload, item.Download)
	}
	var other types.Session
	if err := db.Where(&types.Session{ID: 8}).First(&other).Error; err != nil {
		t.Fatal(err)
	}
	if other.Available != 50 {
		t.Fatalf("the next session on the allocation may move %d, want the 50 the session's two peers left", other.Available)
	}

	// A direct session with a byte cap: what the earlier peer moved and the
	// chain does not hold yet is not the new peer's to move again.
	ctx, service, db, account = admissionRig(t, 50)
	capped := baseSession(9, account.String(), ctx.Address().String())
	capped.MaxBytes = capped.MaxBytes.AddRaw(1000)
	direct := &scriptChain{session: nodeSession(capped)}
	if _, apiErr := admit(ctx, direct, admitRequest{AccAddress: account, ID: 9, PeerData: first, Request: []byte("1")}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	moved(first, 100, 200)
	if _, apiErr := admit(ctx, direct, admitRequest{AccAddress: account, ID: 9, PeerData: second, Request: []byte("2")}, nil); apiErr != nil {
		t.Fatal(apiErr)
	}
	var capRow types.Session
	if err := db.Where(&types.Session{ID: 9}).First(&capRow).Error; err != nil {
		t.Fatal(err)
	}
	if capRow.Available != 700 {
		t.Fatalf("the reconnected peer may move %d, want the 700 the cap leaves", capRow.Available)
	}
	moved(second, 400, 300)
	if _, apiErr := admit(ctx, direct, admitRequest{AccAddress: account, ID: 9, PeerData: third, Request: []byte("3")}, nil); apiErr == nil || apiErr.Code != 8 {
		t.Fatalf("a reconnect past the session's cap: %v, want refused with code 8", apiErr)
	}
}

// TestAReplyThatCannotBeSignedIsNotSent: when the node cannot sign its reply
// the client gets 503 and no configuration, and what the handshake added is
// taken back: a new session's peer and row, a reconnect's new peer (the
// session stays held, without one). A kept answer takes nothing back. Each
// retry with the key working is answered, signed.
//
// Rules: [HS-5].
func TestAReplyThatCannotBeSignedIsNotSent(t *testing.T) {
	r := newRetryRig(t, 50)
	key := secp256k1.GenPrivKey()
	r.own(key, 7)
	unsigned := func(name string, got reply) {
		t.Helper()
		if got.status != http.StatusServiceUnavailable || got.header != "" || got.payload != "" {
			t.Fatalf("%s: %+v, want 503 and no reply", name, got)
		}
	}

	r.signer.fail = true
	unsigned("a new session", r.post(t, key, 7, peerRequest("one")))
	if r.service.HasPeer([]byte("one")) || rows(t, r.db) != 0 {
		t.Fatal("a new session the node could not answer kept its peer or its row")
	}
	r.signer.fail = false
	wantAnswer(t, "the retry", r.post(t, key, 7, peerRequest("one")), "assignment-2")

	r.signer.fail = true
	unsigned("a reconnect", r.post(t, key, 7, peerRequest("two")))
	if held := r.peers("one", "two"); held["one"] || held["two"] || rows(t, r.db) != 1 {
		t.Fatalf("a reconnect the node could not answer: %v, %d rows; want the session held without a peer", held, rows(t, r.db))
	}
	r.signer.fail = false
	wantAnswer(t, "the reconnect's retry", r.post(t, key, 7, peerRequest("two")), "assignment-4")

	r.signer.fail = true
	unsigned("a kept answer", r.post(t, key, 7, peerRequest("two")))
	if !r.service.HasPeer([]byte("two")) {
		t.Fatal("a kept answer the node could not sign took the session's peer out")
	}
	r.signer.fail = false
	wantAnswer(t, "the kept answer's retry", r.post(t, key, 7, peerRequest("two")), "assignment-4")
}

// legacyService is the handshake fake with the service information the
// legacy endpoint answers with: the listen port first.
type legacyService struct{ handshakeService }

func (legacyService) Info() []byte { return []byte{0xca, 0x6c} }

// legacyScript is scriptChain with the account the legacy endpoint checks the
// signature against.
type legacyScript struct {
	*scriptChain
	account authtypes.AccountI
}

func (c legacyScript) QueryAccount(sdk.AccAddress) (authtypes.AccountI, error) { return c.account, nil }

// TestTheLegacyEndpointRefusesTheShieldedPoolsSessions: even when the
// operator turns it on, the legacy endpoint refuses a session the shielded
// pool started, a direct one the chain marks and one under a subscription
// only the pool's index names, with words that name the current handshake;
// it refuses too when the chain does not say. Another session is admitted,
// and the current endpoint serves the pool's sessions.
//
// Rules: [HS-16].
func TestTheLegacyEndpointRefusesTheShieldedPoolsSessions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	key := secp256k1.GenPrivKey()
	account := sdk.AccAddress(key.PubKey().Address())

	legacy := func(t *testing.T, chain *scriptChain) (*httptest.ResponseRecorder, *fakeService, *gorm.DB) {
		t.Helper()
		ctx, service, db, _ := admissionRig(t, 50)
		ctx.WithService(legacyService{handshakeService{service}})
		ctx.Config().Node.IPv4Address = "203.0.113.1"
		chain.session = rebind(chain.session, account.String(), ctx.Address().String())
		sig, err := key.Sign(sdk.Uint64ToBigEndian(7))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]string{
			"key":       base64.StdEncoding.EncodeToString(randomBytes(t, 32)),
			"signature": base64.StdEncoding.EncodeToString(sig),
		})
		g := gin.New()
		g.POST("/accounts/:acc_address/sessions/:id",
			addSession(ctx, legacyScript{chain, authtypes.NewBaseAccount(account, key.PubKey(), 0, 0)}))
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/"+account.String()+"/sessions/7", bytes.NewReader(body)))

		return rec, service, db
	}
	marked := &nodetypes.Session{BaseSession: baseSession(7, "", ""), Shielded: true}
	active := &subscriptiontypes.Subscription{ID: 5, Status: v1base.StatusActive}

	for _, c := range []struct {
		name   string
		chain  *scriptChain
		status int
	}{
		{"a direct session the pool paid for", &scriptChain{session: marked}, http.StatusForbidden},
		{"a session the pool admitted under its subscription", &scriptChain{session: planSession(baseSession(7, "", ""), 5),
			subscription: active, allocation: allocation(1000, 0), shielded: true}, http.StatusForbidden},
		{"a direct session in the pool's index", &scriptChain{session: nodeSession(baseSession(7, "", "")), shielded: true},
			http.StatusForbidden},
		{"the chain does not say", &scriptChain{session: nodeSession(baseSession(7, "", "")),
			shieldedErr: errors.New("connection refused")}, http.StatusInternalServerError},
		{"a session of no pool", &scriptChain{session: nodeSession(baseSession(7, "", ""))}, http.StatusCreated},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, service, db := legacy(t, c.chain)
			if rec.Code != c.status {
				t.Fatalf("answered %d %s, want %d", rec.Code, rec.Body, c.status)
			}
			if c.status == http.StatusCreated {
				if service.PeerCount() != 1 || rows(t, db) != 1 {
					t.Fatalf("admitted, yet %d peers and %d rows", service.PeerCount(), rows(t, db))
				}
				return
			}
			if service.PeerCount() != 0 || rows(t, db) != 0 {
				t.Fatalf("refused, yet %d peers and %d rows", service.PeerCount(), rows(t, db))
			}
			if c.status == http.StatusForbidden && !strings.Contains(rec.Body.String(), "POST /") {
				t.Fatalf("the refusal %s does not name the handshake that serves the session", rec.Body)
			}
		})
	}

	t.Run("the current endpoint serves the pool's sessions", func(t *testing.T) {
		ctx, service, _, _ := admissionRig(t, 50)
		ctx.WithService(handshakeService{service})
		ctx.Config().Node.IPv4Address = "203.0.113.1"
		chain := &scriptChain{session: rebind(marked, account.String(), ctx.Address().String()), shielded: true}
		request := []byte(`{"public_key":"abc"}`)
		sig, err := key.Sign(append(sdk.Uint64ToBigEndian(7), request...))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(HandshakeBody{
			Data:      base64.StdEncoding.EncodeToString(request),
			ID:        7,
			PubKey:    pubKeyPrefix + base64.StdEncoding.EncodeToString(key.PubKey().Bytes()),
			Signature: base64.StdEncoding.EncodeToString(sig),
		})
		g := gin.New()
		g.POST("/", handshake(ctx, chain, nodeSigner(t)))
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		if rec.Code != http.StatusOK || service.PeerCount() != 1 {
			t.Fatalf("the current endpoint answered %d %s with %d peers", rec.Code, rec.Body, service.PeerCount())
		}
	})
}

// rebind gives a session its account and node, which the test learns only
// once its node exists.
func rebind(s sessiontypes.Session, account, node string) sessiontypes.Session {
	switch v := s.(type) {
	case *nodetypes.Session:
		c := *v
		b := *v.BaseSession
		b.AccAddress, b.NodeAddress = account, node
		c.BaseSession = &b
		return &c
	case *subscriptiontypes.Session:
		c := *v
		b := *v.BaseSession
		b.AccAddress, b.NodeAddress = account, node
		c.BaseSession = &b
		return &c
	}
	panic("a session of another kind")
}
