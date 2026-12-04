// SPDX-License-Identifier: Apache-2.0
// Modified from sentinel-official/dvpn-node @ 62bde16 (2024-01-25). See NOTICE.

package types

import (
	"math"
	"time"
)

// Session is a local row for an on-chain session whose peer this node serves.
//
// Download, Upload and the duration the node reports are totals for the whole
// on-chain session, not just for this node process: the chain refuses a
// MsgUpdateSession whose bytes or duration are lower than what it already
// holds, and a session outlives a node restart (the client reconnects with the
// same session id while the VPN service's per-peer counters start again from
// zero). So admission records what the chain held at that moment in
// BaseDownload, BaseUpload and BaseDuration, and the counters the service
// reports are added on top of that.
//
// The row has no soft delete (gorm.Model's DeletedAt): a delete removes it,
// and with it the wallet address and peer key. CreatedAt is when the peer
// was admitted; UpdatedAt is the last write, which gorm sets.
type Session struct {
	ID           uint64 `gorm:"primaryKey;uniqueIndex:idx_sessions_id"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Subscription uint64 `gorm:"index:idx_sessions_subscription_address"`
	Key          string `gorm:"uniqueIndex:idx_sessions_key"`
	Address      string `gorm:"index:idx_sessions_address;index:idx_sessions_subscription_address"`
	Available    int64
	Download     int64
	Upload       int64
	BaseDownload int64
	BaseUpload   int64
	BaseDuration int64 // nanoseconds
	// MaxDuration is the time an hourly session paid for, in nanoseconds; 0
	// for a session without hours. The chain pays such a session for the
	// duration the node reports, up to these hours, so time served beyond
	// them is never paid.
	MaxDuration int64
	// RequestSum is the SHA-256 of the peer request the session's peer was
	// admitted for; nil for a peer the legacy endpoint admitted, which sends
	// none.
	RequestSum []byte
	// Result is what the service returned when it admitted the peer
	// (WireGuard's tunnel addresses, OpenVPN's client certificate and key),
	// from which the handshake's reply is rendered. A client whose reply was
	// lost asks again and is answered from it: the services differ on an
	// admission made twice, and the data plane is not touched.
	Result []byte
	// ServedBefore is what the session's earlier peers moved on this node
	// since it was admitted, once a later peer replaced them (Readmit): the
	// service counts the new peer from zero, and the allocation counts it
	// all.
	ServedBefore int64
}

// Report is what the node sends the chain for a session: cumulative totals,
// as the chain refuses a report lower than the last one.
type Report struct {
	ID       uint64
	Download int64
	Upload   int64
	Duration time.Duration
}

// ServedBytes is what this node process has moved for the session: the
// reported totals minus what the chain already held when the peer was
// admitted, with what the session's earlier peers moved before a later one
// replaced them.
func (s *Session) ServedBytes() int64 {
	return AddCounters(AddCounters(s.Download-s.BaseDownload, s.Upload-s.BaseUpload), s.ServedBefore)
}

// Readmit moves the row on to a peer that replaces the session's earlier one
// at now. The service counts the new peer from zero, so the totals the row
// holds become its base, and what the earlier peers served is carried in
// ServedBefore. The duration goes on from what was served: until now when
// the earlier peer was still connected, until the row's last write when it
// had gone already, as an evicted peer's has.
func (s *Session) Readmit(now time.Time, connected bool) {
	until := s.UpdatedAt
	if connected {
		until = now
	}

	s.ServedBefore = s.ServedBytes()
	s.BaseDuration += int64(max(until.Sub(s.CreatedAt), 0))
	s.BaseDownload, s.BaseUpload = s.Download, s.Upload
	s.CreatedAt = now
}

// AddCounters adds two byte counters, saturating at the largest int64
// instead of wrapping: that is the chain's counter limit, and a wrapped sum
// would be negative.
func AddCounters(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}

	return a + b
}

// Usage turns the service's counters for the session's peer, which count
// from the moment the peer was added, into the totals to store and report:
// what the chain held when the peer was admitted plus what moved since, at
// most the largest int64. moved is false when nothing moved in either
// direction since the last write.
func (s *Session) Usage(peer Peer) (upload, download int64, moved bool) {
	upload = AddCounters(s.BaseUpload, peer.Upload)
	download = AddCounters(s.BaseDownload, peer.Download)

	return upload, download, upload != s.Upload || download != s.Download
}

// Duration is the session duration to report: what the chain held at
// admission plus the time this node has served the peer.
func (s *Session) Duration() time.Duration {
	return time.Duration(s.BaseDuration) + s.UpdatedAt.Sub(s.CreatedAt)
}

// PaidTimeUsed says whether the session has used the hours it paid for once
// its peer has been served until at; a session without hours never has.
func (s *Session) PaidTimeUsed(at time.Time) bool {
	return s.MaxDuration > 0 && time.Duration(s.BaseDuration)+at.Sub(s.CreatedAt) >= time.Duration(s.MaxDuration)
}
