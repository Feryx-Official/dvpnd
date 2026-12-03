# Chain and keys: how the node talks to the chain and signs

The node admits sessions and reports usage on what its RPC endpoints answer, and it
signs transactions unattended, so its key lives on the server. IDs as in
`test/README.md`.

- **[CH-1] RPC endpoints must be https, unless they are on loopback.** The node trusts
  what its RPC answers, without light-client proofs; plain http lets anyone on the path
  answer instead.
- **[CH-2] With `[keyring] granter`, every transaction is one MsgExec from the hot key,
  with the granter paying the fee.** The node account, which receives the earnings,
  then stays in a wallet off the server, and a break-in takes only a key that can send
  the node's messages.
- **[CH-3] The granter is a valid address and never the signing key itself.**
- **[CH-4] A hot-key node refuses to start without its grants, and warns before they run
  out.** Every transaction would fail; the error names the grants to make. A grant or
  allowance expiring within the warning window is logged at every start.
- **[CH-5] The chain's "authorization not found" answer means no grant, not a fault.**
  The chain answers a Grants query for a missing grant with an error of code Unknown;
  read as an RPC failure, it hid the grant the operator had to make (found in the mainnet
  test of 9.4.0).
- **[CH-6] The message types the node asks grants for are exactly the ones it sends.**
  `dvpnd keys authz-commands` prints them; a grant for the wrong type URL is a grant the
  node can't use.
- **[CH-7] The fee allowance the node asks for covers what it spends.** The expected
  fees are a status update and a session report per interval, at the configured gas
  and price.
- **[CH-8] Every RPC remote is tried in turn, and each one's error is logged.** A remote
  that redirects or refuses must not stop the node while another one works, and the
  operator must see which ones failed.
- **[CH-9] The granter's fee allowance is found on whichever page the chain lists it.**
  Anyone can grant an allowance to any address. Read from the first page only, a hundred
  dust grants that sort before the granter's made a hot-key node refuse to start.
- **[CH-10] Queries to a remote reuse its connection.** The node keeps one RPC client
  per remote. One per query opened a new connection, with its TLS handshake, every time,
  and a client handshake costs the node up to three queries.
- **[CH-11] One transaction call pays for one transaction at most.** A transaction a
  block included is never sent again, whatever its code. One a remote took but no block
  included within `rpc_tx_timeout` is left to land, and the session report does not send
  its sessions again, unless the chain shows no block can include it: the account's
  sequence has moved past it and no block holds it. A lost reply is answered by sending
  the same bytes again. Only a transaction whose sequence another one used builds a new
  transaction, refused at CheckTx for it or taken and shown unable to land; any other
  refusal is not sent again. Before, every error was retried with a new transaction up to
  five times, so a failure the chain recorded could be paid five times. Waiting for every
  taken transaction lost a session report on a live node: right after one transaction
  landed, a remote a block behind took the next at the sequence the first had used, and
  the report sent on a restart was cleared without reaching the chain.
- **[CH-12] The node serves only the network its operator names.** A new configuration
  has no chain ID and no RPC address, so a node nobody pointed at a network refuses to
  start; the installer and the Docker runner ask for both and refuse a malformed one
  before writing anything. The defaults named the Sentinel chain and its public RPCs, so
  a Feryx node left on them joined another network.
- **[CH-13] The default gas margin covers well over the gas a transaction's state can
  grow by between its simulation and its block.** Other transactions in between change
  what it reads: on a four-validator test network a status update used 7.4% more gas
  than simulated, because a session bought on the node landed first, and at the 5%
  margin then in use it ran out of gas. On a fresh Feryx genesis the next status update
  comes after the chain's status timeout, so one failed update deactivates the node. The
  default is 30%.
- **[CH-14] The messages the node sends are the chain's frozen wire and signer contract.**
  `context/testdata/chain-contract.json` copies FeryxHub's frozen contract (its Phase 3
  fixture) for the four messages the node sends: type URL, wire bytes, signer bytes, and
  the address prefixes the chain takes and refuses. The messages the node builds match
  every entry, with their signers as the node's codec resolves them, through the chain's
  own signer extraction, and the copy matches the chain's fixture in the library the node
  links. Since FeryxHub's Phase 4d the node builds on the chain's own SDK 0.53 library.
- **[CH-15] A usage report is the node's own: one message for each of its sessions, all in
  one transaction, and no proof signature in any.** FeryxHub bills usage on the node's
  report, within what the session prepaid, and refuses the setting that would ask each
  report for its session owner's signature: no client makes one, so a node has none to
  attach. The chain's own tests send the report in this shape. A node that attached a
  signature, or split its reports, would no longer be what those tests hold the chain to.
