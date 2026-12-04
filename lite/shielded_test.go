// SPDX-License-Identifier: Apache-2.0

package lite

import (
	"encoding/hex"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
)

// TestTheShieldedPoolsIndexIsReadWithItsOwnKey: the node asks the pool's
// store for the session's entry in the index of the sessions the pool
// started, under the key the pool writes it at (prefix 20, then the
// session's ID in eight big-endian bytes), and reads the answer: an entry
// is a session of the pool, none is not, a chain without the pool's store
// has none, and any other answer is an error, which refuses the session.
//
// Rules: [HS-16].
func TestTheShieldedPoolsIndexIsReadWithItsOwnKey(t *testing.T) {
	f, c := newFakeChain(t)
	var (
		asked  []string
		answer abci.ResponseQuery
	)
	f.store = func(path string, key []byte) abci.ResponseQuery {
		asked = append(asked, path+" "+hex.EncodeToString(key))
		return answer
	}

	for _, tc := range []struct {
		name    string
		answer  abci.ResponseQuery
		started bool
		fails   bool
	}{
		{"an entry", abci.ResponseQuery{Value: []byte{0, 0, 0, 0, 0, 0, 0, 9}}, true, false},
		{"no entry", abci.ResponseQuery{}, false, false},
		{"a chain without the pool", abci.ResponseQuery{Code: 4, Codespace: "store", Log: "no such store: shielded: unknown request"}, false, false},
		{"another store missing", abci.ResponseQuery{Code: 4, Codespace: "store", Log: "no such store: bank: unknown request"}, false, true},
		{"a refusal", abci.ResponseQuery{Code: 1, Codespace: "sdk", Log: "internal"}, false, true},
	} {
		asked, answer = nil, tc.answer
		started, err := c.QueryShieldedSession(7)
		if started != tc.started || (err != nil) != tc.fails {
			t.Errorf("%s: started %v, error %v", tc.name, started, err)
		}
		if len(asked) != 1 || asked[0] != "/store/shielded/key 140000000000000007" {
			t.Fatalf("%s: asked %q, want the pool's index entry of session 7", tc.name, asked)
		}
	}
}
