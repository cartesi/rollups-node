# Invalid outputs root handling

The application supplies an outputs root in the machine state. The node also calculates a cumulative root from
its stored output bytes. Each value has a different use.

| Epoch field | Meaning |
| --- | --- |
| `tx_buffer_data_block` | The first 32 bytes of the CMIO TX buffer in the proved state. This is the root the contracts read. Claim observation compares this value and the machine hash with the chain result. |
| `calculated_outputs_root` | The cumulative root from local outputs. The validator stores it with the normal output proofs. |
| `invalid_outputs_root` | The cause of a local settlement veto, if the final state is a manual accepted yield and the calculated root is available. |

The local certificate requires a nonzero `iflags_Y`, a manual `RX_ACCEPTED` yield, a declared
length of 32 bytes and equal roots. The contracts check the same machine boundary and use the first
32 bytes of the TX buffer. The 32-byte length rule is a check by the node.

The epoch RPC returns `"length"` when the declared length is incorrect. It returns `"value"`
when the length is 32 bytes and the roots differ. It returns `null` if the epoch is certified,
the calculation is pending or the final state does not permit settlement. Read the epoch status
and calculated root to identify a pending calculation.

Reinitialize a pre-release database that uses the previous input or application status schema.

## Computation and actions

Computation continues after an invalid outputs root (IOR) verdict. For Dave, the node builds the PRT commitment from the
actual state hashes and stores it, the calculated root, the output proofs and `CLAIM_COMPUTED` in one transaction.
Authority and Quorum store the calculated root, output proofs and `CLAIM_COMPUTED`. The PRT commitment is specific to Dave. A failure rolls back the result and its proof writes. The application health can remain `OK`.

| Operation | IOR epoch |
| --- | --- |
| Compute the true result and store normal proofs | Permitted when the required local sources are available. |
| Join the Dave root tournament with the true commitment | Permitted under the existing deployment, source, clock, funding and signer checks. |
| Stage or accept the Dave result | Refused, including accept after another party stages the result. |
| Send a PRT sentry declaration for the epoch | Refused. |
| Authority submission/acceptance and Quorum vote/acceptance | Refused. |
| Observe another party's staging or acceptance | Continues. A matching machine hash and declared root do not cause divergence. |
| Query stored epochs, output bytes and proofs | Continues. A local output proof does not validate a different accepted declared root. |

Unknown roots also block publication and useful joins. A missing predecessor calculation makes an epoch with no
new outputs wait for adequate evidence. The node does not substitute the previous declared root.

An empty Dave epoch keeps the preceding machine state and declaration. If that declaration is wrong, the empty
epoch still has IOR. Its calculated root keeps the preceding calculated value. An epoch with inputs can declare
a corrected root; its own final certificate determines publication eligibility. There is no permanent publication
veto for every later epoch. In Authority and Quorum, the node can publish an eligible later claim while an
earlier window has no stage. A later accept finalizes the earlier inputs and makes their refunds unavailable.
This can happen before the node sees any stage for the withheld window. The planned window-order rule is a
separate change. The same risk applies to claims that other parties publish under the current contracts.

Dave creates the next sealed epoch and tournament only when the current result is accepted. Inputs can already
accumulate and execute in the OPEN successor. If this node is the only settler and withholds an IOR result, the
next sealed tournament will not appear. Another party must stage and accept the winner for that progression.
Both calls are permissionless. A root winner makes its result available for settlement by an actor with the
machine validity proof; this node's veto does not stop another actor. A join alone does not establish a winner.
Without a participant and a winning candidate, the root can finish as `ROOT_FAILED` and cannot be staged.
The guardian can instead foreclose the application. A root winner does not expire. A join alone is not active
dispute defense. The node defends its true commitment with dispute moves, also when another
account joined it.

Bond recovery is separate from settlement. A finished root tournament can permit recovery without stage or
accept. The first join of a commitment fixes its claimer and recovery recipient. An actor that copies a join
and gets it included first pays its own bond and becomes that claimer. This does not transfer a bond already
paid by this node. The node recognizes the true commitment by its root; recovery still requires its signer to
be the recipient.

Real terminal inputs retain their execution-stop rules. A later terminal input does not replace an earlier
computed epoch's root evidence or remove that epoch's existing eligibility. When an accepted input declares the wrong length, the input completes and the node logs a WARN with
the declared and expected lengths. The final state of the epoch supplies the length for its certificate.

## Automatic output and report payloads

The node reads up to 2,097,152 bytes for each automatic output or report. When the guest declares a larger
payload, the node uses the bytes in the transmit buffer and continues execution. An accepted input keeps one
output per output yield in the order of the yields. Each output gets the next index, including a truncated
output. Reports keep their order. The normal input result rules determine which data the node stores after
rejection. Inspect returns the bounded report bytes in its existing response.

The validator computes the outputs root from the stored output bytes. When that root and the final machine
declaration satisfy the certificate, the truncated output follows the normal publication and proof rules.
If the roots differ, the node withholds the epoch result. Clients can still read the stored bytes and the
proofs for the locally calculated root. The contract determines whether a proof can execute an output.

## Operator signals

When the machine returns an advance result with truncated automatic payloads, the manager emits one WARN with
`condition=automatic_yield_payload_truncated`. The record gives the application name, epoch index, input
index, largest declared length, buffer limit and counts of truncated outputs and reports. It describes the
yields that the machine read before the node checks the final proof and stores the result. The output count
can include yields from a rejected input. The node discards those outputs.

The node can run the input again during replay or during recovery after a failed store or snapshot
publication. Each run can emit the WARN. To count affected inputs, filter for this condition and
`request=advance`. Within one node and application registration, count each combination of
`application`, `epoch_index` and `input_index` once. Inspect uses the same condition with the request ID.
It can report truncation from a partial response. Use the epoch's `invalid_outputs_root` field to check
the settlement verdict.

The Validator emits `condition=ior_settlement_withheld` at ERROR after the result transaction commits.
The record includes the application, epoch, consensus, cause, declared length, both roots, health,
foreclosure block and epoch status. The application or this node can be wrong. Check this node first.

After service restart, the Validator reads stored verdicts once for each enabled application that it first
encounters. It retries incomplete recovery without blocking otherwise eligible computation. Recovery includes
`FAILED`, `DIVERGED` and `CORRUPTED` applications; their computation and sending restrictions still apply.
Successful recovery is not a periodic historical scan. New findings are reported at their producer, and the
existing consensus observers report the current held winner, staging and acceptance. No reminder timer or alert history is stored.
These logs are diagnostics, not durable notifications: a crash or an uncertain commit response can suppress
the immediate message. The epoch fact and publication veto remain; restart recovery can report the stored fact.

Recovery uses the epoch row only. It reports `observation_source=stored` and `join_state=not_checked`,
with the commitment and tournament identities when available. These identities do not prove that a join
was sent or observed. Recovery does not read each commitment and tournament or report their standing.
Use the normal observers and API to inspect join evidence and the age of the tournament snapshot.
The shared detection point also reports `not_checked`.

When the PRT observer confirms that the current sealed epoch has a compatible tournament winner but its IOR
result is not staged, it emits `ior_winner_settlement_withheld` at ERROR. The node withholds local settlement;
without settlement by another actor, the next sealed epoch cannot start. Ask the guardian to review foreclosure.
The record identifies the epoch, tournament, winner and observation block/hash/policy. It does not call a join
active dispute defense. The same current winner is reported once per service instance, without a historical
inventory or a periodic reminder. Stage, acceptance or application inactivation retires the marker.

If join is not observed near or after the join-close block, check the coverage and age of the projection,
the transaction and the commitment on chain. A delayed projection can omit an included or copied join. Only
confirmed absence with joins closed rules out a new root join. It does not rule out defense of an existing join.

An observed staged IOR result has the ERROR condition `ior_result_staged`. The settlement observer
reports the stage block, staging period, `acceptance_from_contract_block` and observation evidence.
In PRT, the record also states if all configured sentries agree and if the staging period has elapsed.
Unanimity can make accept possible before the time-based block. When observed before that block,
`acceptance_observed_eligible_block` gives a block by which early acceptance was possible. Under `finalized`,
the observer keeps its first such confirmation for the stage in the current service instance. After restart,
it can find a later confirmation. Under `safe` or `latest`, the field describes the current provisional
observation. A first observation at or after the time-based block can report the timer.

The observer repeats a pending-stage ERROR when a visit confirms the stage, at intervals of at least 30 seconds.
The next visit depends on observation progress and application paging. A confirmed accept also finalizes
the inputs in earlier covered windows. When the observer confirms coverage of a stored withheld epoch, it
reports `ior_inputs_finalized` and states that its refunds are lost. Coverage can be observed without a stage
for that epoch. Coverage alone leaves the local epoch status unchanged. `ior_result_foreclosed` ends the stage
alert and leaves the refund rule for unfinalized inputs in effect. The observer can report these outcomes again
after restart if the epoch is still eligible for observation. Under `safe` or `latest`, a branch change can
also cause a new observation.

The PRT observer also reports a staged result for a stored epoch of an
enabled application in `FAILED`. For a matching IOR result, it uses
`ior_result_staged` at ERROR. For other results, it uses
`condition=prt_failed_result_staged`. A match with a checked outputs root
gives a WARN. A different result, a missing local result, or a match
without an outputs-root verdict gives an ERROR. A match without a verdict
has `outputs_root_verdict=unknown`.

Read `local_result` before the guardian decides. With `no_local_result`,
the node did not check the result, and the staged result can be correct.
Read the reason for `FAILED`. With `different`, check this node first.
If its local result is correct, the guardian must foreclose before
acceptance. If the result matches a checked local result, foreclose only
if the application is wrong.

The record gives the stage block, the staged machine hash and outputs
root, and `acceptance_from_contract_block`, which is the stage block plus
the staging period. When the observer sees that all sentries agree
before that block, `acceptance_observed_eligible_block` gives the block
where it observed that acceptance was already possible. A change in
sentry agreement on the generic path prompts a new record. Otherwise,
the observer repeats the record on checked visits at least 30 seconds
apart while the same result is in stage.

An acceptance that covers the epoch or a confirmed foreclosure ends
the repetition. For a generic stage it observed, the node logs
`condition=prt_failed_stage_finished` once, at the level of the stage
record. An acceptance finalizes the inputs of the epoch. Their refunds
are unavailable. A foreclosure closes the stage window. Refunds remain
available for unfinalized inputs. The observer tracks the stage and its end in memory.
If an acceptance or a foreclosure occurs during a restart, the node can
miss the last record for the generic stage. Repetition also stops while
the application is disabled or outside `FAILED`. A
failed snapshot or block check pauses the alert for that visit. If the
observer has a checked stage but cannot confirm a stored foreclosure,
it can still report the deadline with `foreclosure_unconfirmed=true`.

The diagnostic leaves application and epoch states as they are.
`cartesi_getEpoch` shows the stored local epoch and can show previously
recorded settlement information. To check current on-chain progress,
run `cartesi-rollups-cli contract consensus APP_ADDRESS`. A covering
acceptance advances the current sealed epoch past `epoch_index` and
covers that epoch's input range. The node needs the local epoch row to
compare it with the chain. Under `finalized`, the first alert can arrive
after acceptance at the chain head.

An observed matching acceptance retains IOR evidence. The observer reports it as
`ior_result_accepted` even when it first sees stage and accept together. Authority/Quorum signals
here refer to stored local epochs. Their independent observer can also compare claims for omitted empty windows;
these signals do not add IOR classification for such claims. Quorum's existing INFO for a matching foreign vote includes
`invalid_outputs_root` and the epoch index. A foreign vote alone does not mean the claim is staged.

For retained IOR epochs, the Authority and Quorum observer checks the stored
local result and stage evidence. Only Quorum uses `CLAIM_SUBMITTED`. It preserves normal event evidence, transaction hashes and comparisons
with other claim keys. A point read can confirm acceptance but cannot identify its transaction; only an
observed event supplies that transaction hash. With `finalized`, it keeps complete scan progress in memory.
Repeated visits at the same checked head do not rescan that history. Under `safe` and `latest`, each visit scans from the epoch
boundary again. Those modes keep their observation behavior but do not get this reduction of repeated RPC work.
Their work per visit grows with claims after the retained epoch; the scan routine imposes no fixed work limit.
Use `finalized` for deployments that can retain IOR epochs.

If a historical scan fails, a compatible positive point read can still supply a projection after its original
block reference is checked again. The scan error remains visible. A slow scan can delay this fallback until it
returns; cancellation or a hard observation failure prevents a new projection. An unavailable check of an old
finalized prefix preserves that entry for a retry, without using it or starting a full replay. A separately
verified positive point can still be reported. A non-canonical finalized prefix is a finality error.
That error stops claim publication and readiness until service restart. Observation can continue; a later
successful observation does not clear that publication stop.

Restart needs a complete historical scan for each retained IOR epoch. With K retained epochs, this work occurs
K times; it is not one shared catch-up scan. An Authority IOR epoch can stay `CLAIM_COMPUTED` while later healthy
claims settle. The observer processes its pages in sequence, so a long scan can delay other applications in
that observer. There is no partial cold-scan checkpoint or universal RPC budget. `safe` and `latest` repeat
this historical work on every visit, including repeated visits at the same head. The searches need contract
state at their historical query blocks. Missing historical state is a read failure, not proof of an empty range.

Failed or incomplete scans remain retryable; no persistent scan table is added. Provisional stage-event repair
reads its known staging block. A submitting Quorum node still checks its own vote history; it does not use a
peer's vote as its own. An orphaned audit hash can need a full repair scan. No provisional scan prefix is saved,
so a transient mixed-branch read cannot become a remembered promise that its history is complete. This does
not add rollback of stored provisional results or prove that every read in one visit came from the same branch.

Two shared helpers also apply to healthy epochs. Stage audit reads only the block supplied by the claim's
staging clock: the contract stores that block and emits the stage event there. Point reconciliation rejects
an invalid or future staging block before refreshing the saved stage evidence.
Each accepted-event scan checks the canonical hash of its observation block after the scan. This also adds
a read for healthy epochs. If the reference changes, the observer retries on a later visit.

For a withheld IOR result, the observer reports a successor that proves input coverage as the end of the notice.
When the database records a foreclosure, the PRT observer reads `isForeclosed()` for the application that Dave
uses, at the hash of
the selected block. If the result is true, the end record gives `observation_source=application_state` and
the observation block and hash. If the call returns false or fails while the block remains valid, the deadline
continues with `foreclosure_unconfirmed=true`. In Dave the local status can stay at `CLAIM_COMPUTED` while the
stage is visible on chain. Other Dave result signals follow their health, deployment and observation gates.

The Validator reports stored stage evidence with its startup verdict. The settlement observers report
active deadlines. At restart, the Validator reports a stored IOR with `epoch_status=CLAIM_ACCEPTED`
if the epoch was accepted. Startup recovery retries a failed read.

A positive staging period is a minimum wait before acceptance when its conditions apply. Dave's unanimous
sentries can bypass the wait; a zero period permits immediate acceptance. The guardian can foreclose before
stage, during the wait or after the wait while no acceptance has occurred. Foreclosure after acceptance does
not undo the accepted root. Observation at `finalized` includes the finality lag. Configure a staging period longer than the
guardian reaction time plus that lag. The settlement service logs `zero_claim_staging_period` once
on first observation of an application with a zero period. Stage and accept can occur in one block.
The guardian cannot rely on foreclosure after observing the stage, including when this node gave a
wrong result. A finalized observation can first report the stage after acceptance.

For example, with stage in block 100 and a period of 20 blocks, period-based acceptance first becomes eligible
in block 120. If `safe` or `finalized` first exposes that stage when the executable chain head is already 122,
the wait has elapsed. Unanimous sentries can permit acceptance earlier; period zero can permit stage and
acceptance in one block. Polling, scans, retries and scheduling add to observation delay. Alert delivery, the
guardian decision, signing and transaction inclusion take more time. There is no universal `period - poll`
reaction window and no early `latest` alert in this delivery. The guardian can still foreclose after block 120
if no acceptance has occurred.

Foreclosure preserves accepted roots. Outputs with a valid proof under one of those roots can execute
after foreclosure if the index is unused and the other output checks pass. An accept can finalize the
inputs that a guardian could otherwise refund. An emergency withdrawal uses the accounts-drive proof
against the last finalized machine state. It needs a correct accounts drive and the state of that
machine. A debit for a voucher that cannot execute is not recoverable from that drive.

Inspect the application and both roots. Assess guardian/foreclosure options for the deployment. The node does
not stage, accept or vote for the IOR result to force progress. A later healthy claim does not remove the
earlier fact. Use the epoch RPC methods to inspect `invalid_outputs_root`, `calculated_outputs_root` and `tx_buffer_data_block`,
`commitment` and `status`.

The conditions below describe observed facts, not a guaranteed period in which an operator can react.

| Condition | Action |
| --- | --- |
| `ior_settlement_withheld` | Compare both roots and investigate the guest declaration and local output evidence. Check epoch and join facts through the API. Do not infer current settlement state from this detection record. |
| `ior_winner_settlement_withheld` | Review the current Dave winner and guardian options. This node will not settle IOR; without another actor's settlement the next sealed tournament cannot start. |
| `ior_result_staged` | Inspect current chain state and guardian options. The recorded sentry and period values are a snapshot. Stage may already have been accepted by the time the record arrives. |
| `ior_result_accepted` | Treat the root as accepted. Inspect output indexes and proofs; foreclosure cannot revoke that root or undo an output already executed. Different local bytes remain unexecuted locally. |
| `ior_inputs_finalized` | The observed accepted result covers these inputs and their refunds are unavailable. Check the accepted result and the observation policy. |
| `ior_result_foreclosed` | The observed foreclosure ended the acceptance window for the withheld result. Check refund eligibility for each unfinalized input. |
| `zero_claim_staging_period` | Stage and acceptance can occur in the same block. Allow for guardian reaction time and finality lag when setting a staging period. |

## Stored output proofs

The node keeps the proof stored when each output's epoch was computed. That proof resolves to the
calculated root of that epoch. The contract requires the resolved root to be accepted. Acceptance of a
wrong declared root does not make a proof against the different calculated root valid.

A later healthy epoch can contain the old output in its cumulative tree and accept a different root. The
old proof still resolves to its original root; the node does not replace it with a proof against the later
root. Thus an IOR-epoch voucher can remain unusable through the stored proof even after a healthy acceptance.
The cumulative calculation also carries a local root error into later epochs. To correct such
an error in stored output evidence, rebuild the database with the corrected node.

If a later epoch accepts exactly the original calculated root, the original proof can pass that root check.
For example, an input can correct the declaration without adding outputs. Other execution checks still apply.
An index already consumed on chain cannot execute again, even if a valid proof for the local bytes is later
available. A new proof does not undo an earlier execution of different bytes.

## Output execution observations

`OutputExecuted` gives an index and bytes. It does not identify the accepted cumulative root used as proof.
A later accepted invalid declaration can authorize different bytes at an earlier local output index. This can
happen before local validation discovers IOR.

For a known local index with different bytes, the EVM Reader records a diagnostic and continues the successful
scan. It leaves application health unchanged and does not mark that different local output as executed. Matching
outputs in the same batch keep their normal execution update. The API can therefore show the local output
as unexecuted while the chain bitmap says that its index is consumed. Those local bytes cannot execute at
that consumed index. Admissible claim comparisons still detect a machine-hash or declared-root disagreement
when sufficient local result evidence and an eligible reconciliation path are available. The event diagnostic
does not replace detection for epochs that are never compared, or for later damage to local raw output bytes.

The following limits remain:

- The scanner starts this search only when a local voucher is pending. Events outside an eligible scan
  do not necessarily receive this diagnostic, even if an accepted IOR root permits their execution.
- An executed index absent from the local output table prevents this application's execution-event cursor
  from advancing. If that index never exists locally, later execution records for this application can stay
  unprocessed permanently, even with application status `OK`. Other applications have their own scan progress.
- A skipped mismatch leaves the local executed-output count below the chain counter. Later scans can perform
  extra first-block lookups. This delivery does not add an execution-event counter or replace that scanner.
- An absent local index or failed cursor write can cause a mismatch event to be read again. The named
  `output_execution_mismatch` WARN contains the index, lengths and keccak hashes instead of full payloads.

## Separate work

The limit of 65,536 outputs and 65,536 reports per input still applies. An advance that exceeds a count limit
fails with an explicit execution error and can set the application to `FAILED`. Count and memory budgets
and snapshot redesign remain separate work.
