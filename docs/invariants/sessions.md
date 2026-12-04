# Sessions and usage: what the node is paid on

A session is paid on the chain; the node serves it and reports its usage with
`MsgUpdateSession`. Breaking these rules either costs the operator earnings (usage not
reported, a report refused) or gives clients service nobody pays for. IDs as in
`test/README.md`.

- **[SL-1] Every service reports each peer under the key the node stored:
  `base64(peer data)`.** The usage job looks rows up by that key; a peer reported under
  any other key is treated as unknown, and its usage is never reported.
- **[SL-2] The totals the node stores and reports are what the chain held when the peer
  was admitted plus what the service counted since.** A session outlives a node restart
  and the service's counters start again from zero, while the chain refuses a report
  lower than the last one. The reported duration is built the same way. A connection's
  bytes count once, also when it ends while a pass reads them, and a peer's counters
  start at zero when it is added, also when an earlier session used the same peer.
- **[SL-3] Usage that moved in either direction is stored.** A pass that sees only the
  download grow still stores it, reports it and checks the allocation.
- **[SL-4] Admission is checked and recorded under one lock, which the jobs share.**
  Concurrent handshakes cannot together exceed `max_peers`; a session never holds two
  peers and a key never serves two sessions, not even under a retrying client or a
  replay ([SL-23] says which handshakes for a session the node holds are answered).
- **[SL-5] A peer whose session row cannot be written is removed again.** A peer without
  its row would be served unmetered until the next pass.
- **[SL-6] Only an active session of this node, held by the signing account, is
  admitted.** The chain is asked for the session; a missing or inactive session, another
  account's or another node's is refused. A plan subscription must be active and the
  account must hold an allocation on it.
- **[SL-7] Admission enforces the session's byte cap and the plan allocation.** The
  allocation counts what this node has served on it but not yet reported, the account's
  connected peer up to the handshake included, so a client can't start session after
  session on usage the chain hasn't seen yet.
- **[SL-8] An account has one peer at a time.** A new handshake from the account evicts
  its earlier peer, whatever session either serves: a node session, or a plan session
  on the same subscription or another.
- **[SL-9] A connected peer the node holds no session for, or that has used its
  allocation, is removed.** A plan session's allocation headroom is the max_bytes the
  session query gives it, and zero means none is left, not no cap.
- **[SL-10] A session the chain has ended loses its peer, and its row once the chain
  marks it inactive.** A session the chain cannot be asked about waits for the next
  pass; the rest of the pass goes on.
- **[SL-11] One session the chain refuses does not hold back the other reports.** The
  chain fails a whole transaction for one bad message (a session deleted between the
  query and the send), so the batch is checked again and resent without it, and then
  one session at a time. During an RPC outage the batch waits for the next pass instead.
  The start sends its final reports ([SL-14]) the same way.
- **[SL-12] A failed job pass never stops the node, and is tried again soon.** An RPC
  outage or a daemon that doesn't answer is logged and the pass run again after 15
  seconds (or its interval, if shorter), not a whole interval later: one failed status
  update would otherwise leave the node without one for two intervals. A pass that
  succeeds waits for its interval. Stopping would cut every client's tunnel and restart
  the node into the same outage. A job that panics hands an error to the node, which
  then stops the service cleanly (see [RT-2]).
- **[SL-13] The node reports at least as often as the chain requires, with room for a
  failed update.** The chain deactivates a node (ending its leases and plan links), and
  ends a session, whose last update is older than its `status_timeout`; whatever the
  operator configured, the update intervals never exceed a third of it, so one failed
  or late update and the next one still land inside it, and a new session's first
  report comes before its first deadline. At 80%, one missed update was already too
  late.
- **[SL-14] A restart doesn't strand clients.** Session rows left by the previous run
  point at peers that no longer exist and would make a reconnect fail with 409. At start
  the node reports what those sessions moved that the chain doesn't have yet (if the
  chain still takes a report for them: active, or pending within their final-report
  grace), each report bounded as in [SL-21], then clears the table.
- **[SL-15] A usage update writes both columns, zero included.** A struct update skips
  zero values, which would leave an old figure in place.
- **[SL-16] A removed peer is cut off at once and can't come back.** OpenVPN kills the
  client's connection and denies its reconnect; Hysteria kicks it; WireGuard and the
  other proxies drop the peer. When the kill or the kick fails, the peer is refused at
  its next connection but stays registered, and its open connection counted, until a
  later pass cuts it off.
- **[SL-17] An hourly session's peer is cut off when the hours it paid for are used.**
  The chain pays such a session for the duration the node reports, up to the hours the
  client deposited for, so time served beyond them is never paid. Admission refuses a
  session that has used them and records them; the usage pass removes the peer once
  they are served, also while it idles, and the pass that asks the chain removes it
  too, for a row written before the node recorded them. The usage of a peer cut off is
  still reported.
- **[SL-18] What a peer moved is stored before the node lets it go.** A handshake that
  evicts an account's earlier peer first stores what that peer moved since the last
  pass, and the node runs one more usage pass before it stops the service; the next
  pass, or the next start, reports it. The usage pass reads the counters under the
  admission lock, so figures read before an eviction never overwrite what it stored.
- **[SL-19] An OpenVPN client certificate is valid for as long as the node's authority.**
  A session the node keeps reporting stays active until its bytes, its hours or its
  subscription run out, and OpenVPN checks a certificate's dates at every connect, so the
  seven days a certificate used to last could cut off a session still paid for. Who may
  connect is decided over the management interface at every connect and renegotiation
  (SL-16), not by the certificate's dates.
- **[SL-20] Usage arithmetic never wraps.** The node keeps byte counters as int64 and the
  chain refuses a total past the largest one (FeryxHub's counter limit). Totals the node
  stores saturate there, and the counters a check adds up are added as the chain's
  integers: a wrapped sum went negative, which the chain refuses as a report and which
  left a peer far past its allocation connected.
- **[SL-21] A report never claims more than the chain records for its session.** The
  chain refuses a report past a session's limits, and with it every other report in the
  transaction (FeryxHub FX-002, FX-010, WI-9). The total bytes stop at the session's byte
  ceiling as the session query gives it, a direct session's purchased bytes or a plan
  session's allocation headroom G − (U − S), and at the counter limit. An hourly direct
  session's duration stops at its paid hours and at the service time the chain observed:
  up to the latest block, which the block the report lands in never precedes, or, once
  the session is pending, up to its cancellation, since the final-report grace is not
  billable time. A cut report keeps what the chain holds and splits the rest by what
  each direction moved; what the peer moved beyond the cut is service nobody pays for,
  and is not claimed. The tests check reports against the chain library's own checks.
- **[SL-22] A report is sent only when it adds bytes, or an hourly session's time, that
  the chain does not hold; a refused report is tried again only while the chain keeps
  the session.** A session at its ceiling, or whose peer idles, gets no report, so the
  chain's idle timeout ends it: the node never keeps a session alive with reports that
  add nothing. A report the chain refuses, over its quota when another session used the
  allocation in between, is tried on the next passes, each with a fresh bound, and stops
  once the chain ends the session ([SL-10]).
- **[SL-23] A session the node holds is answered again for its own account, on the
  current endpoint only.** A client whose reply was lost, or that comes back with a new
  key, must not be stranded on a session it paid for. A handshake at `POST /` signed by
  the session's account, for the same peer request while its peer is in place, gets the
  configuration the service returned at admission, kept in the session's row and signed
  again, with nothing changed on the data plane. Another peer request or key, or the
  same with its peer gone, replaces the session's own peer (the account's other peers
  go, [SL-8]); the row moves on to the new peer: the totals it holds become the new
  peer's base, what the earlier peers served still counts against the allocation
  ([SL-7]), and a byte cap leaves the new peer only what the chain and the row have not
  counted. Such a session is not refused as full while its account holds a peer, since
  its admission takes that peer out first. Another account's handshake for it, a key
  another session holds, and the legacy endpoint asking for it again are refused with
  409: that endpoint's signature covers the session id alone, so a replayed request
  could otherwise take the session over with another peer key.
