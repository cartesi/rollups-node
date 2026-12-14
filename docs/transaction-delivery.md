<!-- (c) Cartesi and individual authors (see AUTHORS) -->
<!-- SPDX-License-Identifier: Apache-2.0 (see LICENSE) -->

# Transaction delivery

The node submits transactions to advance application consensus and recover its
PRT bonds. Claimer handles Authority and Quorum. PRT handles DaveConsensus.
Each role has its own signer and sender. Within each role, an observer and a
publisher run independently.

The observer stores protocol facts in PostgreSQL, using `finalized` by default. The publisher reads
those committed facts and checks current contract state before sending. A slow
observation does not stop checks of a transaction already being published.
RPC acceptance does not prove that an action executed or changed protocol state.

The database stores no signed transactions or delivery journal. After a restart,
the node reconstructs useful work from protocol facts and contract state. This
design supports new deployments. This pre-release changes the initial database
schema to retain the epoch where execution or root validation stopped. Use a
fresh database and re-ingest the chain when upgrading an existing deployment;
there is no migration or inferred cutoff for an already populated database.
Changes to a database's registered chain, observation policy, submission mode
or signer are not supported.

## Prepare a deployment

- Set `CARTESI_BLOCKCHAIN_DEFAULT_BLOCK` to `latest`, `safe` or `finalized`.
  The node defaults to `finalized`. All contributing services must use the same
  policy. The provisional modes, `latest` and `safe`, have no rollback after a
  reorg: stored inputs or protocol facts can become invalid, and an operator may
  need to stop the node and rebuild its database. A rebuild cannot undo a claim
  or bond payment that already executed. Startup reports the lack of rollback.
  The sender keeps only its current transaction and releases that record when the
  latest mined nonce advances. It does this for every observation policy. `latest`
  makes no mandatory finalized read. `pending` is unsupported.
- Give Claimer and PRT different, code-free EOA addresses. Do not attach pending
  EIP-7702 authorizations to these accounts.
- Run one submitting process per signer. Independent deployments do not
  coordinate through their databases. Do not send from an active node's signer
  with the CLI or another wallet. If another program accidentally uses the
  wallet, the node reconciles nonce changes and retries at its polling interval.
  Lost-publication races with advancing nonces produce rate-limited warnings. A warning does
  not prove another program is using the signer. Stopping the competing program
  does not withdraw transactions it already sent. Those can keep occupying the
  nonce until mined, replaced or dropped from the provider's pool. Stop the submitting service before using
  a wallet to replace a pending transaction. Inclusion is not guaranteed during
  continued competition.
- Use one node deployment per database and one active process per service role.
  A split deployment runs its different service roles against that database.
  Stop the current processes completely before starting replacements. Use a
  stop-first rollout, for example Kubernetes
  [Recreate](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#recreate-deployment).
- Use a provider that supports canonical block-hash account reads and contract
  calls through EIP-1898, and gas estimation at a block number.
  Estimation sizes gas; exact hash-pinned simulation authorizes publication.
  Use one consistent RPC endpoint for the contributing
  services; its replicas must give coherent state and log results.
  It must serve state at the selected observation head
  and historical state, logs and headers for catch-up. Open Claimer epochs need
  state at their last processed block, even when the policy is `latest`. Retention
  must cover the oldest unreconciled epoch or cursor, including downtime and
  computation backlog. Verify the provider's actual query support; there is no
  universal block-count cutoff. PRT counter baselines
  come from committed database events; they do not require state at the saved cursor.
  PRT searches still need historical counter views within the next unread interval,
  starting at tournament creation for a first observation. An isolated bond recovery
  also needs historical recovery views. Retention must cover the oldest unread
  interval of any observed tournament, including a newly discovered child.
  Its cursor can lag behind the EVM Reader. Missing state stops that tournament's
  observation without cursor progress. Input scans and Claimer observation can
  require older contract state.
  In particular, Claimer reads accepted-claim counts at an open claim's epoch end;
  a provider that prunes that state can stop observation until archival state is available.

## Use a development chain

Development and local environments use `latest` because their chains do not
reorganize. Both integration targets accept `DEFAULT_BLOCK=latest`, `safe` or
`finalized`. The default is `latest`; an inherited
`CARTESI_BLOCKCHAIN_DEFAULT_BLOCK` is preserved unless `DEFAULT_BLOCK` is explicit.
The selector applies the same observation policy to all contributing services:

```sh
make integration-test-local DEFAULT_BLOCK=finalized
make integration-test-with-compose DEFAULT_BLOCK=finalized
```

`SHARD` and `NODE_TOPOLOGY` keep selecting the tests and deployment topology.
Local tests use your running Anvil with its existing finality settings. Compose
tests with `finalized` use a 64-block finality lag; other policies use the ordinary
devnet settings. CI adds two finalized cells that select three delivery suites:

```sh
make integration-test-with-compose DEFAULT_BLOCK=finalized SHARD=delivery-finalized NODE_TOPOLOGY=all
```

The focused profile stays within the normal job budget. Selecting every suite
with `finalized` takes longer and can exceed that budget. Compose CI cells that
select the basic standalone suites also run the short-deadline delivery fixtures.
On the host, run those separately with `make delivery-test`. Use Anvil with
`--slots-in-an-epoch 1` to match the short finality delay of the devnet.

`eval "$(make env)"` exports the development settings directly. Use
`eval "$(make env DEFAULT_BLOCK=finalized)"` to select finalized observation for
other local commands. Both development Compose files also default to `latest`
and accept the full node setting as an environment override.

Use a fresh database when changing policy; changing a database's saved policy
is unsupported. The node's unconfigured default remains `finalized`. The selected policy controls stored protocol facts. Publication checks and
in-memory transaction retirement use latest mined state in all three modes.

## Connect PostgreSQL

The observer and publisher use the ordinary repository pool.
The database coordinates protocol facts within one deployment; it does not
coordinate wallets used by independent deployments.

Repository operations used by delivery have a two-minute client deadline,
including connection acquisition and database work. A shorter caller deadline
takes precedence. Deletion respects the CLI's explicit timeout and has a short
lock-wait limit. A failed or timed-out operation leaves the affected work for a
later polling iteration. Shutdown cancels outstanding work.

Configure PostgreSQL's
[idle transaction timeout](https://www.postgresql.org/docs/17/runtime-config-client.html#GUC-IDLE-IN-TRANSACTION-SESSION-TIMEOUT)
and [TCP dead-connection detection](https://www.postgresql.org/docs/17/runtime-config-connection.html#GUC-TCP-KEEPALIVES-IDLE)
for the node's connections. A client deadline cannot guarantee that a partitioned
server receives cancellation or releases transaction locks promptly. The idle
transaction timeout covers idle transactions; active statements need an
appropriate server-side statement timeout. Allow enough time for expected
observation commits and deletion work when choosing these server limits.

A large PRT observation interval can hold its application's row for seconds.
The EVM Reader and application removal use the same row. Removal can report a
lock timeout while observation commits; retry it after that transaction finishes.
Each refresh pass can repeat these locks and database writes; this cost is not
limited to discovering a new tournament.

## Publish a transaction

Each publisher asks its planner for **Publish**, **Wait**, or **Cancel**:

- Publish supplies a useful protocol action and its transaction request.
- Wait keeps the current transaction while a read or protocol waiting period is incomplete.
- Cancel requires positive evidence that the current action is obsolete. It asks
  for a zero-value self-transfer at that nonce. It cannot revoke an already sent transaction.

The sender reads one coherent latest block and the signer's mined nonce. It
checks the service publication guard, obtains a fresh fee quote, estimates gas at that block number,
and simulates the exact
sender, target, calldata, value, gas and fees at that block hash. Bond recovery
also has to return true. A successful gas estimate alone does not authorize a send.

After signing, the sender checks the service guard and current eligibility again. A
normal new block does not require another signature. A changed nonce, orphaned
preparation block, failed read or obsolete action prevents that POST. A failed
read does not authorize cancelling or replacing unrelated useful work.

The sender stores signed bytes before POST. It reuses a valid current envelope
when a fresh quote cannot clear its replacement threshold. It has no application, epoch, deadline or consensus rules;
the Claimer and PRT planners own those decisions. Each role keeps its own
publisher loop and in-memory sender.

Each HTTP request and each signing operation is bounded by
`CARTESI_BLOCKCHAIN_HTTP_REQUEST_TIMEOUT`. KMS HTTP requests also use this timeout.
The KMS request receives the caller's deadline and cancellation directly.
A pass can contain many requests and take longer than this timeout. Its finite
candidate budget limits work, not elapsed time. Each delivery database operation
has its own client deadline and also receives service cancellation. These limits
do not impose one deadline on an entire observation or publication pass.

## Choose a fee ceiling

`CARTESI_BLOCKCHAIN_TX_MAX_FEE_PER_GAS` is optional. Its value is a positive decimal
integer in wei. It caps dynamic `maxFeePerGas` and legacy `gasPrice`. Without it,
there is no operator price ceiling. It does not bound total expenditure.

For dynamic transactions, the sender uses a fresh quoted tip and a cap based on
the current base fee. It clamps the cap to the optional ceiling and the tip to
that cap. After a price refusal, it retries once with the tip equal to the actual
cap, without increasing the cap. This fallback can pay the full cap as the
price per gas, rather than the usual base fee plus quoted tip.

Legacy mode uses a fresh suggested gas price. Its one price-refusal retry uses
the greater of a ten-percent increase, rounded up, or one additional wei, then
applies the optional ceiling.

For the same current action, the sender reuses valid bytes while a fresh quote
cannot increase both fee fields enough to replace them. For cancellation or a
different selected action, it raises the quote to at least the cached bid's
ten-percent replacement step, with a strict increase of at least one wei.
The optional ceiling still applies. Once that replacement is retained, ordinary
polling reuses it; polling alone does not keep increasing the bid.

If that replacement step exceeds the ceiling, the sender tries the fresh capped
quote. The earlier copy might have left the pool. A definite refusal preserves
the old record. This can restore progress after eviction, but cannot force a
surviving older bid out of the pool above the configured ceiling.
While that copy remains, a pass can make two refused attempts and two signing
requests. No transaction fee is spent for a refused POST, but KMS requests can cost money.

A cached cap must cover the current base fee plus the smaller of the cached tip
and the fresh quoted tip. Merely covering the base fee can leave a zero effective
tip. In that case, or when cached gas is insufficient, the sender repairs the
envelope using the same bounded replacement step.

Retained bytes do not prove that the pool admitted them. After a definite
replacement-underpriced reply for the same action, the one retry uses the fresh
quote, including its full-cap tip. This can displace an unknown older bid after
restart and a lost reply. An ambiguous or mixed transport failure keeps its
uncertain result and does not authorize this price retry.
In legacy mode on a base-fee chain, a retained gas price must exceed the base fee.
A full-cap retry's tip also sets the minimum tip for later replacements at that nonce.

These rules do not guarantee replacing an arbitrary older transaction. If the
fresh quote cannot clear a provider's replacement threshold, the old transaction
can remain pending. Check the stalled-nonce warning's reply and the INFO
`Transaction publication` entry for that nonce. Its `fee_cap` and `tip` show the
attempted quote. Compare them with the configured ceiling. The operator may need
to fund the signer, increase the ceiling or use another provider.
Lowering the ceiling cannot cancel an already sent transaction or reduce its price.
Private relays need a verified release policy; public-pool progress assumptions
do not establish that every relay will release obsolete work.

These replacement steps target the supported pool profile; another provider can
require a larger bump. A fresh market quote can exceed the minimum step.
There is no reserved cancellation fee headroom or wallet reservation.
The sender checks the current
transaction's maximum gas cost plus value against the current balance. A join
uses the contract's required bond; there is no configurable join-bond cap.
The funding check before estimation uses only a minimum gas allowance. Its
reported amount is a lower bound; the final padded allowance can require more funds.
PRT estimates join gas with zero fees to avoid an RPC limit based on the signer's balance.
If the provider refuses that estimate with a JSON-RPC error, the sender tries
once with the real fee quote at the same block number. If that estimate returns
a JSON-RPC error, the sender reports `gas estimate refused`. Exact simulation
and signing use real fees.
If the node repeatedly reports `gas estimate refused`, check the reported
cause before the join deadline. It can identify a contract revert, the signer's
balance or a provider restriction.
If the provider rejects the zero-fee estimate and its balance check also
rejects the real-fee estimate, the node logs the throttled WARN
`PRT transaction could not publish; planning will retry` with the provider's
cause, which can be `execution reverted`, and gives no funding ERROR. A
successful estimate lets the node check the balance against the padded gas
allowance and report a funding ERROR if that check fails.

For a dispute move, the sender estimates gas with the real fee quote first.
If the provider refuses that estimate, the sender estimates once with zero
fees at the same block number. If that estimate succeeds and the balance cannot
pay the padded gas at the fee cap plus the value, the node logs the funding
ERROR `prt_dispute_insufficient_funds` with the deadline and the missing
amount. In each other case, the node reports the refusal.

To check whether the endpoint accepts zero-fee estimates, use this read-only
command with the configured signer EOA. Set `RPC_URL` to the endpoint and
`SIGNER` to its address.

```bash
cast rpc --rpc-url "$RPC_URL" eth_estimateGas \
  "{\"from\":\"$SIGNER\",\"to\":\"$SIGNER\",\"value\":\"0x0\",\"input\":\"0x\",\"maxFeePerGas\":\"0x0\",\"maxPriorityFeePerGas\":\"0x0\"}" \
  latest
```

For legacy fees, replace `maxFeePerGas` and `maxPriorityFeePerGas` with
`gasPrice` set to `0x0`. A hexadecimal gas result confirms that the endpoint
accepts this simple estimate. It does not prove that a join is eligible or that
all estimates with zero fees will succeed. The command does not sign or send a
transaction. Repeat the check when you change the endpoint.

### Fund the PRT signer

Calculate the balance to keep available before a defense starts.

1. Add the root and child bonds the signer can still have to pay before it can receive a refund.
   Read the bond amounts from the applicable tournaments.
2. Count the transactions that can be included before the next time you can fund the signer.
   Include failed transactions that can be included during that period. A different participant
   can finish a match before your leaf proof is included, and the proof transaction can revert.
3. For each transaction, multiply its padded gas limit by the maximum fee per gas you plan to pay.
   Add these amounts and the total for the bonds. Apply this calculation to the simultaneous
   defenses assigned to the signer. If you configure no fee ceiling, monitor price changes and
   update the calculation.

A bond in a live tournament is already outside the signer's balance. Count it again only if
the signer can have to pay another bond of that amount. You can use a refund to reduce the
funding requirement after it reaches the signer.

When `CARTESI_FEATURE_SENTRY_ENABLED` is on, include one vote per epoch and Dave contract
for each slot that the signer can use. A slot rotation can let the signer vote
again in the same epoch. Also include a possible neutral self-transfer for an
obsolete vote. The sender reserves one fee increase for an ordinary replacement.
If a vote or its neutral is pending, keep that fee margin until the nonce
advances. This also applies when you restart the node.

All applications of the node use one PRT signer, and a pending sentry vote holds its
nonce. While the node runs, it sends no vote for another application until that nonce
advances. Ordinary PRT work can replace the vote. The neutral for an obsolete vote keeps
the reserved fee margin, so the pool can refuse it. The nonce advances only when a
transaction at that nonce is mined: the vote, its neutral or a replacement. A restart
does not release the nonce. After a restart, the node does not know the pending vote.
It can sign a new vote at the same nonce, also for another application. If the new vote
has the same bytes as the pending vote, the pool can reply that it already knows that
transaction. The `Transaction publication` INFO then shows `reply=already-known`, and the
node keeps that vote as its pending vote. If the pool no longer has the pending vote, it
can accept the new vote. Otherwise the pool refuses the new vote as an underpriced
replacement, or the new vote replaces the pending vote if its fee is high enough.

While the vote or its neutral holds the nonce, and ordinary PRT work lets optional work
start, each other application with a ready vote gets a WARN with
`condition=prt_sentry_wait` and `reason=sibling_nonce_held`. The first WARN comes after
30 seconds, and the WARN repeats at most once in 30 seconds. Its `holding_application`,
`holding_epoch`, `cause`, `nonce` and `error` fields identify the held vote. If `cause`
is `vote_pending`, check the fee and the inclusion of the vote. Another `cause` tells why
the held vote waits, or why it is obsolete and the node sends its neutral. If `error`
shows a failed read, repair the provider or the database. If ordinary PRT work does not
let optional work start, the WARN has `reason=signer_not_idle`, and its `cause` field
gives the reason. If the cause belongs to one application, `holding_application`
identifies it. Otherwise `holding_application` is the zero address. If the node knows the
kind of the blocking work, `holding_action` names it. Otherwise `holding_action` shows
`cancel obsolete transaction`, and this value does not identify a pending transaction. In
this WARN, `nonce` is always 0. A held vote does not stop this `signer_not_idle` wait of
the other applications. So when ordinary PRT work holds the signer again, that WARN can
come at once, before a vote is lost.

With more than 8 enabled PRT applications, the node sends no sentry declaration for any
application and logs a WARN with `condition=prt_sentry_wait` and
`reason=application_page_limit`, at most once in 30 seconds.

If the opportunity of an application closes after the node recorded its vote as ready,
the node reads the old slot. It does not read the slot if the closure already shows that
this slot is used. It also does not read the slot after a closure with
`reason=application_disabled` or `reason=deployment_changed`. If the slot is unused, the
node logs a WARN with `condition=prt_sentry_missed`, and that vote is lost. If the node
does not get the slot state, it logs INFO with `condition=prt_sentry_refused` and a
`closed_epoch` field. After a `prt_sentry_missed` WARN, a later lost vote of that
application in the same epoch has no WARN. The node keeps the record of a ready vote only
in memory. After a restart, the node does not have this record. The node also removes the
record when the application is no longer in its list of enabled applications. In these
cases, a lost vote can have no WARN. Without a vote for that slot, the sentries cannot all
claim the staged hash, so the acceptance waits for the end of the claim staging period. A
sentry vote cannot stop an acceptance. Only a guardian foreclosure before the acceptance
can stop it.

For a refused funding check for a join or a dispute move, read the ERROR for the signer,
deadline, balance, required amount and shortfall. The field `retained_attempt`
is true when the sender holds an earlier signed transaction for the same action.
This does not show that a pool has that transaction or that it can be included
at the current base fee. The node does not send it again while the replacement
is not funded. Fund the signer in both cases. A check before gas estimation
gives a lower bound on the required amount. If the provider rejects the
zero-fee estimate and its balance check also rejects the real-fee estimate, the
node logs the WARN described above and no funding ERROR. For a child join, look
for `PRT dispute action could not publish` and use the dispute deadline. Fund
the signer before the deadline and check the next publication result.

Ordinary contract calls add the greater of fifty percent or 150,000 gas to the
estimate. A value-bearing join adds the greater of the full estimate or 150,000
gas, to cover the pairing branch after a peer joins first. An action can supply
a minimum gas allowance, such as bond recovery with its payment callback.
The estimate can raise that allowance to cover chain-specific posting costs.
A neutral self-transfer uses its estimated gas without the contract-call padding.
If the estimator is unavailable on the first attempt or the real-fee retry, the
sender can reuse the gas for the same retained request only when its exact
simulation and fresh checks succeed. New or changed work, including a new
cancellation, waits for estimation to recover. Known estimator refusals retain
their cause and are reported as `gas estimate refused`. Check the named contract
condition, gas allowance, signer balance or provider capability. A transport
failure that prevents preparation is reported as `gas estimate unavailable`.
The sender does not invent a large fallback allowance.
The sender bounds gas by the
block limit and its supported transaction limit. Unused gas is not normally
charged, but the larger limit increases the balance needed before inclusion.

## Understand retries and restarts

There is one preferred current-nonce transaction in memory. There is no signed
transaction journal, inventory of past nonces, receipt accounting pipeline or
cumulative application revert breaker.

A lost reply leaves the outcome unknown. The sender keeps the preferred bytes
for a later pass. If a changed replacement is definitely refused, it preserves
the previous usable request. An ambiguous replacement can coexist with an older
transaction in the network; the cache does not list every distributed version.

Latest mined nonce progress releases the cache, even when observation uses
`safe` or `finalized`. Inclusion consumes a nonce even when execution reverts.
The observer independently records protocol results at the selected policy.
RPC acceptance, an already-known reply and nonce progress do not prove that the
intended protocol action succeeded.

Restart loses the cache. A reorg can restore a consumed nonce after its bytes
have been discarded. The planner reconstructs useful work from computed data
and current contract state. An older higher-nonce copy can execute after the
lower gap is filled. Duplicate or losing-race execution can cost gas; there is
no historical classifier or automatic cumulative spending stop.
The cost depends on the action, calldata and chain gas rules; there is no fixed
gas charge for every duplicate claim.

After a restart with a transaction still pending, replacement-underpriced replies
can repeat until that copy is mined or a fresh quote clears its replacement threshold.
After a reorg to a shorter chain, publication can wait for the head to reach the
earlier preparation height. A failed read does not justify abandoning that record.

A known obsolete current action triggers best-effort cancellation. A later useful
urgent action can replace that neutral request. Neither can unsend old bytes:
a value-carrying join can still win the race and transfer its bond after the
application is disabled or foreclosed. Treat this as residual publication risk,
not a cancellation guarantee.

A provisional reorg can remove the tournament's deployment after join bytes
were sent. If those bytes execute on a branch without its code, the bond becomes
an ordinary ETH transfer: no join is recorded and recovery is not guaranteed.
The address might also contain a different tournament after reordered deployment.
A database rebuild cannot undo either payment. Observing creation at `finalized`
avoids this under the finality assumption; `latest` adds no hidden finalized read.

With `latest` or `safe`, a recorded submission can disappear after a reorg.
The publisher can re-submit the same locally computed claim when current contract
state permits it. The observer refreshes matching canonical transaction and staging
metadata. This repairs delivery of that intent; it does not verify an orphaned input
history. Stored ACCEPTED rows, cursors or terminal health facts can still require a rebuild.
Fresh work is not rediscovered from ACCEPTED rows.

Claimer uses one event-scan path to reconcile submissions and acceptance. It keeps
event transaction hashes for audit. Observation can wait for an application's next
page turn and require more event reads than a receipt shortcut. External acceptance
out of epoch order is valid; the observer identifies the epoch before comparing roots.

Before acceptance, a submitting Quorum node records its own matching vote hash,
separately from the majority's staging block. A replacement canonical own vote can
repair that link. If no own vote survives, the hash can be absent even when peers
stage the claim. A reader without a local signer can record the staging event's
hash. After acceptance, the field can identify the acceptance transaction instead.
A Quorum vote cannot be withdrawn. A divergent result saved from `latest` or
`safe` is also provisional; it can require a database rebuild after a reorg.

## Keep applications progressing

Claim discovery rotates applications by ID, skipping applications without a row
in the requested claim source. Each application has its own epoch
position; another application's epoch numbers do not determine its turn. Each
turn inspects the oldest relevant row and a bounded later window before choosing
work. A waiting oldest row cannot hide all later work, and a busy application
moves behind the next application after its turn.

A ready acceptance takes priority within the visited work. This is not a global
ordering across all applications. The sixteen-candidate pass budget bounds
planning attempts, not RPC count, inclusion delay or unlimited backlog capacity.
New arrivals do not reset the positions of applications already being visited.

A failed preflight candidate waits, and the publisher can try another candidate.
In the Claimer, the candidate waits for a bounded cooldown. In PRT, it waits for
the next publication pass. The polling interval starts a PRT pass, and a
finished dispute preparation can also start one. Normal protocol maturity waits
stay quiet. Persistent named refusals report the application and cause. A
contract race after simulation can still revert on chain and cost gas. The
publisher has no application-wide cumulative execution stop and provides no
total spending guarantee.

A useful current action keeps its nonce while simulation fails or required funds
are absent. Other applications on that role can wait behind it. A failed read
does not prove the action obsolete. PRT can still choose a verified earlier-deadline
join according to its priority rule.

PRT discovers its bounded candidate list once per publication pass. A refused
preparation consumes that candidate's turn. A pass tries candidates with an
earlier deadline first, and the sixteen-candidate pass budget limits its turns.
Thus if sixteen or more candidates with an earlier deadline are refused, a later
candidate gets no turn in that pass. Each pass tries the refused candidates
again, so a later candidate can wait for as long as those refusals continue.
Repair the cause of these refusals. Every selected action still receives fresh
protected validation before POST, including after a head change.

## Size observation and deadline capacity

Use the existing role polling interval and HTTP request timeout.
`CARTESI_BLOCKCHAIN_MAX_BLOCK_RANGE` limits log-range queries in EVM Reader
and Claimer. PRT reads individual blocks found by counter searches and does
not use that setting. There are no delivery pass, candidate, observation or
urgency timeout settings.

Each role normally starts a new nonce only after it observes the previous one
mined. Capacity is therefore limited by inclusion and polling. Rebroadcasts can
make several POSTs in one block; they do not increase useful nonce throughput.
On a chain with 12-second blocks, the ideal ceiling is 300 transactions per hour
per role, before polling, waiting, recovery and failed execution costs. A claim
can need submission and acceptance; a PRT epoch can also need a join and bond
recovery. Size the total action load across all applications below that capacity.
Applications with pending but immature work still take turns in claim rotation.

PRT advances each tournament from its own saved block. When it discovers a new
child, it scans that child and any new descendants through the same endpoint.
That complete unit commits atomically. An existing child advances independently.
A failed tournament read does not roll back another tournament's completed unit.
The application's `last_tournament_check_block` is the highest block of a
stored tournament interval. Each tournament has its own restart position.
The field does not show how far the service has observed the chain.

After the observer stores a complete terminal state with no local bond work,
it stops reading that tournament and logs an INFO with the reason and the
last block stored. Consensus observation continues while the epoch is in
progress. The other tournaments keep their own observation and bond work.
For discovery of defense moves, the publisher can use the stored finish and
bond resolution when the policy view and the current seal identify the same
root. The publisher checks the seal and contract state for each possible
action. A root join, stage, accept or sentry vote can proceed without a saved
root projection.
For a tournament window, the publisher uses events through the lower of its
read block and the stored cursor. It reads the remaining window and compares
each of the six event counts with its contract counter at the read block hash.
It checks that hash again after the read.

The observer reports a closed root join window when the policy view shows
that the exact eligible local commitment is absent. The record gives the
exclusive close block and the policy block. A verified foreclosure before
the close is an exception. The observer does not wait for the EVM Reader's
cursor. See [PRT disputes](prt-disputes.md) for the read limit and closure alerts.

PRT finds event blocks with six cumulative contract counters and FindTransitions.
It fetches all monitored topics once for each tournament address and discovered
block. Standing and refund events accompany counted actions. A separate search
finds a successful bond recovery that has no structural event. The observer checks
event identities and count deltas before it saves the interval. Missing or
inconsistent results leave that tournament's saved block unchanged.
Counter searches can use more RPC calls than one unrestricted range query.
Discovery assumes coherent stable history and a valid saved baseline. An unchanged
counter can skip log retrieval. If a reorg moves a saved event beyond the cursor
without changing the head total, the old range count check could report an error;
counter discovery can miss that inconsistency. This is an accepted limit of
provisional safe/latest observation. It does not provide complete reorg detection
or rollback.

After a complete terminal root observation commits, reader-only mode stops all
queries for that tournament, including bond queries. With submission enabled,
observation stops when the pending bond belongs to a different beneficiary from
the configured signer. A pending bond for the signer remains observed until recovery.
These rules do not stop observation of a mutable child. An inner winner can still
expire. Later staging and acceptance use separate consensus evidence and can
proceed beyond the root's saved block. Deadline diagnostics use the completed
root's saved immutable clock fields and do not query that tournament again.

A stopped root keeps its last observed block and financial snapshot. Its
RECOVERABLE disposition, payment and participant snapshots can remain historical
after a later recovery or payment change. The node does not mark that bond as paid.
The INFO reports retirement after the interval commits. A service restart can
skip a tournament that already meets the retirement conditions. A crash between
the commit and the log can omit the message.

For an enabled application, a committed `ROOT_FAILED` root emits ERROR on each
observation pass, including after restart, until foreclosure is recorded.
This requires a validated observation head, access to the saved application and
tournament inventories, and a successful commit of the complete tournament interval.
An uncommitted `ROOT_FAILED` read does not produce this alert.
Check observation errors if the root alert is absent.
Failed live deployment or consensus-result reads do not suppress the saved-root alert.
The alert identifies the application, epoch and tournament.
The alert does not change application health, so `app status` and `app list` can
still show `OK`; these commands do not show this consensus stop.

If a guardian is configured, contact the guardian now to confirm the failure and
call `IApplication.foreclose()`.
Use `cartesi-rollups-cli foreclose <app-name-or-address>`, signed by the application
guardian configured through `CARTESI_AUTH_*`.
If the guardian address is zero, foreclosure is unavailable.
No protocol clock limits this foreclosure: the root is already closed and has
no active matches or winner.
New inputs and portal deposits can still be accepted until foreclosure.
These new inputs cannot be finalized by the failed consensus, although the node
can still execute them locally.
Foreclosure enables recovery calls; it does not return funds by itself or restart consensus.
Refunds require an unfinalized deposit supported by the refund builder.
Account withdrawals require the configured withdrawal builder and the required proofs.
Previously accepted outputs can still be executed.

The alert reports the saved root observation, not a new check of that root.
With `safe` or `latest`, a reorg can invalidate the saved observation.
On a chain that can reorganize, use a finalized block to confirm the same epoch
and root tournament.
At that block, also confirm `isTournamentFailed = true` from `canStageTournamentResult()`.
Do these checks before foreclosure based on this alert.
This is an operator check.
The node does not add a finalized read in `latest` mode.

One dense tournament or newly discovered subtree can require substantial RPC,
memory and database work before its atomic observation commits. There is no internal
node-count or subtree-size ceiling. SQL statements are chunked within that transaction;
chunking does not cap its total work. Other known tournaments receive separate turns,
but a slow unit can delay the observer's next turn. The sender keeps one current transaction rather than an observation-history inventory.

PRT can replace current protocol work with a ready join that has a strictly earlier
finite deadline. An untimed action has no deadline. The planner owns this choice;
there is no one-use takeover allowance or sticky neutral state. Replacement still
depends on current evidence, funds, provider policy and fees.

Measure observation lag, provider latency, signing time and inclusion time against
the deployed tournament allowance. Independent loops and urgent replacement do not
guarantee meeting a deadline.

## Observe Authority and Quorum claims

Claimer checks `ClaimStaged` and `ClaimAccepted` events for each enabled
Authority or Quorum application. This check also runs in reader mode, after an
execution stop, and after foreclosure. It does not need a local epoch row.
An empty Authority or Quorum epoch has no local row. A claim that covers such an
epoch still needs a check.

For a covered block B, the node first confirms that input discovery reached B
and that all local execution through B passed validation. It then compares both
the machine root and the cumulative outputs root. The last validated roots also
cover later empty epochs. Before the first input, the expected roots come from
the application template and the empty outputs tree. This requires a supported
template whose initial accepted yield declares that empty tree. A claim for a later epoch
alone does not prove a mismatch.

The node records or confirms the integrity finding before it reports a
proved mismatch. An existing integrity finding keeps its first reason.
Monitor `epoch_claim_lost` for a verdict on a local epoch and
`claim_result_diverged` for a mismatch in a window without a local row.
The `stopped_claim_accepted` signal reports acceptance of a different
result for a stopped computation. See [Epoch settlement](epoch-settlement.md#monitoring)
for the evidence and action for each signal.

Without enough local evidence, the node emits
`Independent claim verification is incomplete` at WARN level. The record gives
the cause, the number of pending claims, an example and its acceptance threshold.
Warnings use a stable cause class per application. Changing block numbers or
queue order does not reset the rate limit. This warning does not prove a false
claim. RPC and database failures retain the work. A failed claim check moves to
the end of the pending order so that other claims can be checked. A proved
mismatch remains a barrier until its durable status is confirmed.

The private `application.last_claim_check_block` column records the completed
prefix of claim comparisons. Pending comparisons hold this checkpoint before
their source block. The `last_claim_fact_check_block` column records the
certified stage and acceptance projection independently. A restart resumes
comparison from its checkpoint. The calculated outputs root records completed
local validation. The `foreclosed` flag keeps this evidence and prevents
publication of the epoch.

The provider must serve canonical headers, logs and contract state at the oldest
claim checkpoint needed for replay. A pending claim can hold that checkpoint
for an unlimited time, including after a different claim caused `DIVERGED`.
Use a provider with the required historical state. Missing state stops discovery
for the affected application and causes a warning; it is not an empty history.
The scanner reduces the block range when the sum of staged and accepted event
deltas exceeds an internal target of 256 events. One block is indivisible and must be read whole,
even above that target. A long replay or a dense block can delay new discovery
and local lifecycle observation. The target does not give a fixed time or memory
limit. The separate publisher can still check its current transaction. A repeated
head skips event discovery but still permits local comparison and status retries.

A comparison can leave the pending set once the observer verifies the
result. Quorum can look for the first equal vote independently after a loss.
Foreclosure classification uses its own barrier. It waits for finalized input
and claim-fact coverage through the recorded foreclosure block. The node
marks eligible epochs with no accepted result and retains the claim evidence.

Run the Claimer service for this protection, including on reader or guardian
nodes with claim submission disabled. Disabling or removing an application
stops its protection and alerts. It can also stop observation needed for
withdrawals.

| Signal | Required action |
| --- | --- |
| `epoch_claim_lost`, `claim_result_diverged` or `stopped_claim_accepted` | Check both roots and the named application. Verify whether the stage is still open before using the guardian procedure. |
| WARN with pending local validation | Check input discovery and local execution. A pending claim is not a confirmed mismatch. |
| WARN with an RPC or database failure | Restore the dependency. Check that the provider serves state at the retained checkpoint and range endpoints. |

Detection before acceptance needs enough time for observation and validation.
A zero staging period, node downtime or unavailable evidence can remove that
opportunity. The node reports pending verification; it does not declare a false
claim without validated evidence or promise a guardian response deadline.

## PRT evidence after foreclosure

Recorded foreclosure stops new PRT participation and retains evidence for
eligible sealed epochs, including empty epochs and seals in the foreclosure
block. The manager retains the machine through execution and healthy `CLOSED`
finalization; validation then uses stored data.

After finalized input and seal coverage both reach the foreclosure block, the
node marks epochs before or at that block when their acceptance locator is
absent. The flag keeps the epoch status and the local proof. Classification
does not wait for the input drain, local validation or root completion.
A successor seal records acceptance for the preceding epoch even while a
local proof is unavailable.

The observer can compare each completed root against a local result. A
[computed stop epoch](stop-epoch.md) follows the same terminal-root checks. A
different final state or a different accepted outputs root records
`CLAIM_LOST` and makes the application `DIVERGED`. Bond recovery remains
independent. A deployment that fails admission does not get the flag or a
local claim verdict. The seal reader can still record raw acceptance.

Root completion has no finite deadline and needs no runtime while waiting.
Active roots and mutable children can require continued RPC work; complete
immutable descriptors can be reused under the
[observation rules](#size-observation-and-deadline-capacity).
Limited notices do not limit requests or total cost.

Completion requires complete trusted history, matching machine rules and
compatible contracts visible at the observation bound. It assumes
`DaveAppFactory` deployment or a verified application-to-consensus relationship;
passive completion does not verify the reverse link. A consensus deployed after
foreclosure outside the factory can remain invisible to the bounded historical
scan. The selected policy and the `safe`/`latest` reorg limits remain those in
[Prepare a deployment](#prepare-a-deployment).
A machine snapshot restores runtime state, not missing historical evidence.

Result observation for applications without foreclosure keeps the existing
policy. In that path, a later `DIVERGED` finding can still prevent comparison
of earlier accepted epochs.

## Execution stops and integrity findings

An execution stop (`GUEST_EXCEPTION`, `MACHINE_HALTED`, `MCYCLE_OVERFLOW` or
`UNEXPECTED_YIELD`) at epoch P stops the application machine. The node records later inputs as
`NOT_EXECUTED` and computes the result for epoch P and later epochs from the fixed state. See
[Machine stop and foreclosure](stop-epoch.md).
An enabled application can still validate and complete a valid, complete epoch
before P: Authority/Quorum submit or accept, and PRT join, stage or accept.
The earlier work still needs valid proofs, signer authorization, time for
inclusion, and all foreclosure and protocol checks. In PRT, the node
defends its commitment of that epoch with dispute moves, also when another
account joined it. This work does not discover every claim of other parties.

A failed runtime closes. During epoch finalization, a snapshot failure that
closes the runtime requires `FAILED`, unless shutdown cancellation was observed. These Advancer rules apply to Authority, Quorum and PRT.
`FAILED` retains unfinished work but stops normal execution, finalization and
claim production; restarting does not clear it. Repair the runtime or storage
cause before using `cartesi-rollups-cli app status <application> enabled` to
permit reconstruction and replay.

Unknown automatic yield reasons do not stop execution. With a later run target,
the emulator interpreter clears the automatic yield flag and resumes execution.
The Sling stop-point loop continues without receiving automatic payloads.
The node reads the reason from HTIF, ignores the data field and does not read
the payload.
It counts each reason per machine request. For a completed machine advance
attempt with ignored reasons, the manager emits one diagnostic WARN. It gives
the epoch index, input index, reasons and counts. The WARN also occurs if a
later proof or collection check rejects the result. Replay can produce another
WARN for the same input. An inspect with ignored reasons also produces one
diagnostic WARN, including when it returns partial diagnostics with an error.
It gives `request=inspect`, the captured `processed_inputs`, reasons and counts.
The inspect count is captured with the fork and can be zero. These diagnostics
do not change the stored result or application status.
If the declared outputs root includes an output missing from the stored outputs,
the validator detects the mismatch when it validates the epoch.

See [automatic output and report payloads](invalid-outputs-root.md#automatic-output-and-report-payloads)
for yields with a declared length above the TX buffer capacity.
An error while reading HTIF or a known payload also makes the application
`FAILED` during active advance. During inspect, these errors fail only that
request.

Machine reconstruction replays stored inputs at startup or after you enable an
application. During replay, an ordinary I/O error in automatic HTIF or
known-payload reception does not itself change the application status. This
applies only if the returned error, including cleanup errors, has no failure
classification that requires `FAILED`. The node logs `Failed to replay machine`
at ERROR level and closes the candidate runtime. The next advancer step can
reconstruct a new runtime if the application remains eligible. The application
does not process new inputs until reconstruction succeeds. An invalid HTIF
word size is an internal failure and makes the application `FAILED`.

With `finalized` observation, a stored `CLAIM_STAGED` row that reads `UNSTAGED`
once the latest head reaches its recorded staging block causes publication to
wait. A warning identifies the application, epoch, recorded staging block and
latest block, at most once per minute for each application and epoch. The latest
read does not itself establish finality. Check that the provider serves coherent
views of the registered chain. A held transaction keeps its signer occupied;
other applications sharing that signer can also wait. The warning does not
cancel or replace that transaction.

The observer uses its configured view to compare the stored local result
with the chosen pair. When the current view is coherent, a certified foreign
stage makes a new local submission obsolete. Recorded foreclosure prevents
publication and can set `foreclosed` independently of local comparison.

The new integrity reason replaces the earlier reason. The database retains the
earliest known stop's typed epoch boundary in `application.problem_epoch_index`,
`problem_kind` and `problem_input_index`. The JSON-RPC `machine_stop` object exposes
this boundary. Check the logs for previous diagnostics.

With `latest` or `safe`, the publisher can repair a vanished stage by resubmitting.
Quorum records an observed equal vote as `CLAIM_SUBMITTED`. A claim can
still need a local vote if a peer sent the observed vote. Transactions distributed
earlier, independent actors and changes after the pre-send check can still affect
the chain.

An unknown consensus-contract claim status is refused. A healthy application can
become `FAILED`; an application stopped at P keeps its status. If a transaction
is already held, this refusal can also hold up other applications on the signer.
Restore a supported contract/provider and inspect the held transaction; restarting
does not revoke already distributed bytes. If the validator cannot build a PRT
commitment proof under a stop, it retries the epoch, which can keep foreclosure
drain pending.

The independent Authority/Quorum check still discovers claims at or after P.
It compares them with the fixed-state result when validated local roots cover
the claim window. It warns when the covered execution cannot be validated.
The seal reader and claimer can record acceptance before local validation. The
foreclosure flag preserves the local proof and the results of later comparisons. Earlier
validated epochs retain their normal reconciliation.

Known limitations:

- An `OutputExecuted` event names an output index and bytes, but not the accepted
  cumulative root proving them. Different bytes produce a diagnostic without an
  integrity verdict. The local output stays unexecuted; the chain can have consumed
  its index. See [invalid outputs root handling](invalid-outputs-root.md) for the
  comparison, stored-proof and scan limits.
- With `EVERY_EPOCH`, finalization after foreclosure can replace the last accepted
  boundary snapshot with a newer unaccepted snapshot. Database proofs do not
  restore machine memory.
- The output reader can stall on an executed output index that is absent locally.
- The node does not support an application whose InputBox holds inputs of the
  application address before the scan start block. For Authority and Quorum,
  the scan starts at the later of the application and InputBox deployment
  blocks. For PRT, epoch 0 starts at the earlier of the application and
  consensus deployment blocks, and not before the InputBox deployment block.
  Two deployments can make such an application: an application that
  destroys itself in its creation transaction after an input, and is created
  again at the same address; or an InputBox that accepts an input for an address
  with no code. The EVM Reader refuses such an application before its first
  scan, and `app register` and `deploy application` refuse to register it.
  For a PRT application, the node does not compute, join or defend its
  tournaments; the PRT service reports the end of each join clock while the
  application is enabled. Support for this kind of application is a new
  feature.

## Disable and remove an application

Disable stops observation, fresh action discovery, useful replacements and bond
recovery at the next iteration. Work already in progress can finish. A transaction
already sent can still execute. Neutral nonce maintenance can still spend fees.
Disabling also stops protection alerts.
`FAILED`, `DIVERGED` and `CORRUPTED` prevent useful publication and can trigger
best-effort cancellation of current work, including when `FAILED` is recoverable.
A missing stop boundary or a failed read is inconclusive: that evidence alone
cannot justify cancelling or replacing retained work. An independently verified
priority replacement still follows the planner's normal rules.
PRT bond recovery is an exception: an enabled application's recoverable bond can
still be returned when its on-chain payee is the configured signer, even when the
application's health is not OK. Disabling the application stops this recovery too.

Removal requires a disabled application and `--allow-abandonment`. This flag
acknowledges that removal ends protection and alerts, deletes the stored state,
and abandons outstanding work. `--yes` skips only the confirmation prompt.
The command does not scan the blockchain or classify outstanding obligations.
Normal observers, transaction preflight and bond recovery keep their own chain
reads; this simplification affects only application removal.

```sh
cartesi-rollups-cli app remove my-app --allow-abandonment
cartesi-rollups-cli app remove my-app --allow-abandonment --yes --timeout 10m
```

The timeout bounds deletion, including lock acquisition. The repository checks
that the application is still disabled when it deletes the row. Observation
transactions preserve their application-row locks and atomic cursor updates.
Removal cannot revoke transactions already sent or in progress; those may still
execute. Check outstanding claims and bonds before deliberately abandoning them.
If the operator removes an application while the Advancer executes one of its
inputs, the Advancer discards the result of that input, logs an INFO line and
closes the machine. The node does not stop, unless the machine does not close.
If the operator also registers another application at the same address before
the Advancer reads the inputs of the removed one, the Advancer logs the INFO
`Application was removed before its inputs were read; ending its pass` and runs
none of those inputs.
The Advancer handles the applications one after the other. While the deletion
removes the stored rows of the application, the Advancer can wait for it, and then
no application advances. If PostgreSQL applies a `lock_timeout` to the node's
connections, a wait for the result of an input that reaches it stops the node.

Retain any required tournament and payee identities for later operator recovery.
Anyone can recover a bond to its on-chain payee. Automatic recovery uses only the
configured signer. The node has no signer registry or manual-recovery CLI.
For a join that executes after removal, the tournament's permissionless
`tryRecoveringBond()` method pays its recorded recipient once the bond is
recoverable. An operator must initiate this recovery after removal.

The former `CARTESI_CLAIMER_MAX_ACCEPT_ATTEMPTS` setting has been removed.
It is ignored; there is no cumulative application revert breaker.

## Respond to operational signals

| Signal | Action |
| --- | --- |
| Waiting for observer registration; service unready | Restore database access or start the contributing observer with compatible chain and observation settings; the service retries |
| Protected RPC read failed or unsupported | Restore a compatible provider; the next iteration retries protected reads |
| Stalled nonce or frozen head | Check provider progress, fees and inclusion |
| `latest_block_old`, `safe_block_old` or `finalized_block_old` | ERROR from the EVM Reader. At each poll, the reader compares the timestamp of a block with the host clock. `latest_block_old`: the age of the latest block is `CARTESI_EVM_READER_LATEST_BLOCK_MAX_AGE` (default 300 seconds) or more. The node does not see new moves of an opponent while the dispute clocks run, and claims wait. The provider does not follow the chain, the chain stopped, or the host clock is ahead. Point the node at a provider that follows the chain. This ERROR comes one time when the age of the latest block reaches the limit. Then it comes every minute while the age stays at the limit or more, so an alert rule with a window of a few minutes stays active. With the `safe` or `finalized` policy, the reader also checks the timestamp of its policy block when the latest block is below its limit or the latest check is off. The policy limit is `CARTESI_EVM_READER_FINALIZED_BLOCK_MAX_AGE` (default 3600 seconds). The reader reports `safe_block_old` or `finalized_block_old` with the block number when its age reaches that limit. Input reading, tournament joins and epoch completion wait for a new block under that policy. Check that the provider advances the selected head. A stalled `finalized` head on Ethereum indicates a finality incident. The policy ERROR comes one time when the age reaches the limit. It repeats every 10 minutes while the age stays at the limit or more. The latest and policy ERRORs have different timers. The policy ERROR can come immediately after the latest block moves again. The check depends on the host clock: a host clock that is ahead gives a false ERROR, and a host clock that is behind delays the ERROR. Zero turns off a check. Use zero for a chain that mines blocks only on demand. The ERROR does not stop the node and does not change readiness |
| Named gas, balance or price limit | Inspect the required and available amounts |
| Claim publication waiting for funding or a policy limit | Check the named gas, balance or price limit. A funding amount before estimation is a lower bound |
| Same action still needed after nonce advancement | Check contract state and accidental wallet sharing. This symptom does not prove another publisher exists or that our transaction reverted |
| Claim or PRT publication lost a race while signer nonce advanced | Check other users of this signer and provider consistency; stop competing senders and inspect pending transactions |
| Replacement underpriced for a new action | A pre-restart or foreign transaction can already occupy the nonce. Stopping its sender does not remove it; wait for inclusion or replace it with the submitting service stopped |
| Gas estimate unavailable | Restore the estimator; new work waits, while suitable retained bytes can still be simulated and reused |
| Gas estimate refused | Check the returned cause: contract state, gas allowance, signer balance or provider support. This is not necessarily an estimator outage |
| Join near its deadline | Check observation lag, backlog, signing and inclusion time |
| `prt_different_final_state_joined` | This INFO identifies a different commitment and its join event. See [Machine stop and foreclosure](stop-epoch.md) for the separate defense warning and guardian procedure. |
| `prt_rival_without_node_join` | When a joined commitment has another final state and the commitment of the node is not joined, the PRT service also logs one WARN for that root, one time while the service runs, for an application that is not foreclosed. The WARN gives the block at which the join window closes and tells that the guardian must foreclose before the accept if the node does not join. When the node sends transactions, the WARN comes only when a root observation at or after the block A + G has no commitment of the node. A is the latest block at the first observation, in this run of the service, that has the root and the local result of the epoch without the commitment of the node. G is the response budget of the root tournament, which the WARN gives in `response_budget`. It is the margin that the node allows for its root join to land. The WARN is not final: a join later than its margin can land after it. In reader mode, and while the application is `FAILED`, the WARN comes at the first observation of the rival. Under `FAILED` the node sends no root join, and the WARN compares the rival with the stored local result. The WARN does not come for a root whose winner has the local final state. The service withholds this WARN when the root finishes without a winner. The order holds when the root observation of the node covers the join. There is one more case when the node sends transactions: if the first observation is closer than G to the end of the root tournament, a rival can win before the block A + G. `DIVERGED` then comes first, and the WARN does not come for that root. If that observation fails and the chosen result comes from the accept or from a stored winner, `DIVERGED` can come first, and the INFO and the WARN do not come for that root. Check the join and transaction before the close as described in [Epoch settlement monitoring](epoch-settlement.md#monitoring). |
| Claim candidate refused; retrying after cooldown | Check the named signer against the Authority owner or Quorum validator membership |
| Claim or PRT publication deferred | Check the named cause; recoverable failures produce rate-limited warnings and retry |
| PRT transaction could not publish; planning will retry | Check the named action and cause. For a join, compare the remaining deadline with signing and inclusion time |
| PRT application action could not be planned; other applications can continue | Check the named application's read or planning failure; other applications retain their turns |
| PRT cannot publish consensus action with the registered contracts | Check the named contract link or geometry; staging and acceptance for that application are paused |
| Action prefixed with "cancel obsolete" | The node is trying to replace a sent action; check funds, the fee ceiling and pool replacement policy |
| PRT cannot join a tournament | Check the named geometry, registration link or missed join window; protection for that epoch is unavailable |
| `prt_sentry_config` | At startup, INFO with `effective=off` or `effective=on` gives the state of `CARTESI_FEATURE_SENTRY_ENABLED`. WARN with `effective=reader`: the option is on, but claim submission is off, so the node sends no sentry declaration. Turn the option off on a node in reader mode |
| `prt_sentry_role_checked` | INFO at the first read of the sentry slot of the signer in the Dave contract of the application, and when the slot changes. `slot=0` means that the signer is not a sentry. Check that `slot` is the slot that you expect |
| `prt_sentry_role_permanent` | WARN at the first check of the sentry list of the application. The Dave contract has no sentries, or the signer has no slot and the sentry manager is the zero address. No rotation can give a slot to the signer, so the node cannot declare for this application. If the node must declare, check the sentry configuration of the deployment with the application owner |
| `prt_sentry_signer_not_registered` | WARN, at most once in 30 seconds in one epoch. The signer in the `signer` field has no sentry slot in the Dave contract of the application, so the node does not declare for it. If the signer must declare, ask the sentry manager to rotate a slot to that address |
| `prt_sentry_slot_used` | INFO. The slot of the signer already has a declaration in the epoch, so the node sends no vote for it. With `closed_epoch`, the slot of a ready vote was used when the opportunity of that epoch closed. No action |
| `prt_sentry_dissent` | WARN, one time for each epoch and hash. The node plans to declare its computed hash `declared_hash`, and the root winner has another hash, `winner_hash`. `phase` is `root_winner` before the stage and `staged` after it. With this vote, the sentries do not all claim the staged hash, so the acceptance waits for the end of the claim staging period. A vote cannot stop the acceptance. Check the result of this node first. If it is correct, ask the guardian to foreclose before the acceptance |
| `prt_sentry_deployment_unverified` | WARN, at most once in 30 seconds. The deployment check of the application is not complete, or it changed while the node planned the vote, so the declaration waits. Read `dispute_deployment` with `cartesi-rollups-cli app status <application>` and the WARN `PRT deployment verification waits for evidence` |
| `prt_sentry_deployment_refused` | WARN, at most once in 30 seconds. The deployment check refused the application, for example because the deployment is incompatible with this node and emulator, so the node sends no declaration for it. Follow [Runtime verification for Dave](epoch-settlement.md#runtime-verification-for-dave) |
| `ior_settlement_withheld` | Inspect the declared and calculated roots, join evidence from the normal observers and guardian foreclosure options. See [invalid outputs root handling](invalid-outputs-root.md) |
| `ior_result_staged` | An observed IOR result is staged. Check the source block, staging period and guardian options; the observation policy does not guarantee time to act |
| `prt_failed_result_staged` | A pending epoch of a PRT application in `FAILED` is staged. Read the staged pair and `local_result`. Check the acceptance clock and the guardian's options on chain |
| `ior_result_accepted` | A matching IOR result was accepted. The local finding and publication veto remain; check the stored-proof and consumed-index limits |
| `inputs_before_scan_start` | The node does not support the application: its InputBox holds inputs of it before the scan start block. The application is `FAILED` and stays enabled. The node stores no input or epoch of it and computes and settles nothing for it. For a PRT application, the node does not compute, join or defend its tournaments; the PRT service reports the end of each join clock while the application is enabled. Disable it with `app status <app> disabled`; enabling it again gives the same result |
| `output_execution_mismatch` | Compare the named output index, sizes and hashes. Local bytes stay unexecuted even when the chain consumed the index; the event alone does not establish divergence |
| Recorded submission or provisional staging is absent from the current chain | Check provider consistency or a provisional reorg; same-claim delivery can recover, but invalidated inputs require a rebuild |
| Input observation is inconclusive | The count and logs disagree; the cursor stays unchanged and the next poll retries. Restore a coherent provider if failures persist |
| Finality or call-content contradiction | Stop and investigate; do not edit saved facts to force progress |
| Claim publication waiting: recorded staging contradicts latest view | Check endpoint/chain consistency and compare the named blocks. The observer can wait for staging maturity; a held transaction also holds the shared signer |
| Claim loss, provisional foreclosure or an epoch evidence conflict | Follow the signal and recovery instructions in [Epoch settlement](epoch-settlement.md#monitoring) |

Alert on sustained publication-deferred, could-not-publish, waiting-for-funding,
stalled-nonce or frozen-head warnings, and on join-deadline or cannot-join warnings.
Monitor `prt_rival_without_node_join`, read timeouts and confirmed join closures
as described in [Epoch settlement monitoring](epoch-settlement.md#monitoring).
A single recovered read failure or normal shutdown cancellation does not need an
operator alert. Readiness alone does not detect every persistent publication
refusal.

A protected-state contradiction stops the affected publisher and makes it
unready. The process stays up so it can report the fault. The stop is held in
memory; a restart clears it. First verify the provider and saved evidence, because
restarting does not repair a real contradiction.

With `latest` or `safe`, a reorg can remove a saved claim or tournament fact.
If the new branch is shorter, the sender waits for the head to reach the pending transaction's preparation height.

Saved cursors can then be ahead of the canonical chain. A provider disagreement
can cause similar symptoms, so check the canonical chain first. If stored facts
came from an orphaned branch, stop the node and rebuild its database before
resuming submission. Do not edit individual facts or the registered policy to
force progress.

Readiness reports hard prerequisites. It does not prove that every application is
progressing or that a deadline will be met. Monitor the progress warnings as well.
The refusal of an application for `inputs_before_scan_start` does not change
readiness. A failed read in that check does, as each failed EVM Reader pass does.
A near-deadline join warning requires an identified current join. Monitor epoch
and tournament observation progress separately.
The sender reads no receipts: it cannot report each included revert or its gas
cost. A repeated-action warning is only a symptom that the protocol still needs
that action after nonce advancement. The PRT observer reads chain receipts
to verify observed stage and successor-seal evidence independently of the sender.
