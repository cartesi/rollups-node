# Epoch settlement

Use `cartesi_getEpoch` to read the epoch status, chain evidence and
`foreclosed` flag. Refresh an epoch while your client needs progress or
evidence that is still absent. A chain acceptance block can appear before
the node computes or accepts the local claim. Wait for `CLAIM_ACCEPTED`
if your client needs the completed local claim. A `CLAIM_LOST` epoch can
get additional submission, acceptance or foreclosure evidence. The
`foreclosed` flag can become true before local work ends. The observation
policy, application health and chain events determine which evidence
becomes available.

Authority, Quorum and Dave share the progress from `OPEN` through `CLOSED`,
`INPUTS_PROCESSED` and `CLAIM_COMPUTED`. The next steps differ.

| Consensus | Progress after `CLAIM_COMPUTED` |
| --- | --- |
| Authority | `CLAIM_STAGED`, then `CLAIM_ACCEPTED`. The submission and stage occur in one transaction. |
| Quorum | `CLAIM_SUBMITTED` for the first observed equal vote from any validator, then `CLAIM_STAGED` and `CLAIM_ACCEPTED`. |
| Dave | `CLAIM_ACCEPTED` after the successor seal and local verification. Use the root tournament for intermediate progress. |

A chain result that differs from the local result can give `CLAIM_LOST`
in each consensus type. `CLAIM_ACCEPTED` and `CLAIM_LOST` are final status
values. Clients must allow for additional status values in later releases.

| Withdrawal state | What to read |
| --- | --- |
| Pending | Read the local progress from `OPEN` to `CLAIM_COMPUTED`. Also check `machine_stopped`, `invalid_outputs_root` and, for Dave, the root tournament status. A stop or a root without a winner can prevent settlement. |
| Settling on L1 | Read `submitted_at_block` for the first observed equal submission from any sender. For Authority and Quorum, read `staged_at_block` for the stage. For Dave, the submission is a join of the exact local commitment root. Read the root tournament for intermediate progress. If `accepted_at_block` is present, the chain has accepted a result and local proof verification can still be pending. |
| Executable | Read `outputs_executable`, get the proof for the voucher and check for an observed execution. The flag is true when the local claim is accepted and its calculated outputs root equals the accepted root. The contract checks each execution. |
| Executed | Read `execution_transaction_hash` on the output. |
| Rejected | Read `CLAIM_LOST` and the chosen hashes. Check the accepted root and execution evidence to determine the effect on a specific output. |
| Ended by foreclosure | Read `foreclosed` and the application's foreclosure block and transaction. The flag can coexist with `CLAIM_LOST`. Check refund eligibility for unfinalized inputs. An account withdrawal uses the proved accounts drive. |

The loss check compares the chain outputs root with the local declared
root in `tx_buffer_data_block`. The `outputs_executable` check compares
the accepted root with `calculated_outputs_root`. Earlier accepted epochs
can still provide executable outputs after a later loss.

For Dave, the acceptance transaction is the transaction that sealed the
successor epoch. Dave stage block and transaction fields are null in this
release. `cartesi_getLastAcceptedEpochIndex` follows local `CLAIM_ACCEPTED`
status. The snapshot release boundary also follows this local status. Dave
can reach it while the submission locator is empty.

A later cumulative root can authorize an earlier voucher with different
siblings. The node serves the proof that it calculated for the voucher's own
epoch. A `CLAIM_LOST` status makes `outputs_executable` false, including
when the chosen outputs root equals the local root.

## Runtime verification for Dave

Use the same node build in all services that share a database. Use a
database with the schema for that build and a supported emulator library.
The Advancer checks the loaded template root against the registered hash.
Plan a node or emulator update for a time when no dispute is active. Keep
the data for each active commitment and its verified opening until the
obligation ends.

The PRT service checks the Advancer's measured machine identity and the
dispute contracts before it uses a deployment. A missing or unreadable
identity pauses PRT publication and local settlement. A confirmed
incompatibility also pauses bond recovery. Install a compatible node and
emulator when the policy check reports a mismatch. Check the open
commitments and their deadlines before changing the installation.

Read `verification` in application responses or run
`cartesi-rollups-cli app status <application>`. The `dispute_deployment`
field contains the last committed check. The `registration` field contains
only a mismatch. A null value means that no record exists. A record can
remain visible while the next check waits for evidence.
A `REGISTRATION` mismatch identifies an incorrect Dave link or InputBox,
or an application whose outputs validator is another consensus
(`consensus_address`). The EVM Reader pauses both Dave input scans for that
application in each pass that reads a different link. When it reads the
registered links again, it continues the scans. It deletes the record when
that read is at the block of the record or at a later block. For
`consensus_address`, keep the application registered and enabled until each
obligation in the `obligations` field of the ERROR closes and each bond is
recovered. The node continues the defense of the epochs that it stored. For
the other causes, register the application with the correct links and verify
the input history before you reuse any retained data.

Use `cartesi_getNodeInfo` to read `emulator_version` and
`advancer_machine_identity`. The first value comes from the Advancer
startup. The second comes from a loaded PRT machine after the Advancer
verifies its state and replays the stored inputs.

## Monitoring

Dave records a submission only when a party joins the root tournament with
the exact commitment root that the node computed. A different commitment
with the same final machine state can still win and give an accepted result.
An empty submission locator means that the node has no published block and
transaction for the exact join. The join can already be in the stored
tournament history while the locator is pending.

To confirm that the exact commitment did not join, first read the root
tournament with `cartesi_getTournament`. Check finalized coverage through
the last block that permits a join, `start_instant + allowance - 1`. A
persisted snapshot with `accepts_joins=false` also gives this coverage.
Then call `cartesi_getCommitment` for the same application, epoch,
root tournament and local commitment. `Commitment not found` establishes
absence in that covered history. An unavailable root or a read error leaves
the result unknown. With `safe` or `latest`, the conclusion is provisional.

Use `finalized` observation for production. The node sets the durable
`foreclosed` flag after finalized input and consensus coverage both reach
the foreclosure block. A true flag stays true. With a fixed `safe` or
`latest` policy, a new database keeps the flag false. Read the observation
policy in `cartesi_getNodeInfo.default_block`. With `finalized`, the flag
can stay false while coverage or admission is pending, or while the
application is disabled, `FAILED` or `CORRUPTED`. Use the application's
`foreclose_block` as evidence of an observed foreclosure.
An absent acceptance locator can mean that the observer is still catching up.

| Signal | Level | Evidence and action |
| --- | --- | --- |
| `quorum_own_signer_voted_different_claim` | ERROR | Inspect the signer's other users and compare the local state with chain history. The observation path reports a certified vote found before the first equal vote. The publisher also checks the vote when it would submit but the signer has already voted. When the source is `publication`, use the observation block and hash to locate the view. The condition can repeat when the publisher revisits the epoch. |
| `quorum_different_claim_voted` | ERROR | Inspect the validator, epoch and vote transaction. The search ends at the first equal vote. The guardian can act before acceptance if the chain stages a different result. |
| `claim_stage_ahead_of_input_coverage` | ERROR | Inspect the stage and its first possible acceptance block. The stage must still be open for foreclosure to prevent acceptance. This early alert is issued once for the observed stage during normal progress. The IOR repetition starts when the main observer reaches the stage. With `safe` or `latest`, a stage can disappear in a reorganization. Check the current chain view before acting. |
| `prt_rival_without_node_join` | WARN | Find the local commitment in the root history as described above. When a joined commitment has another final state and the commitment of the node is not joined, the PRT service also logs one WARN for that root, one time while the service runs, for an application that is not foreclosed. The WARN gives the block at which the join window closes and tells that the guardian must foreclose before the accept if the node does not join. When the node sends transactions, the WARN comes only when a root observation at or after the block A + G has no commitment of the node. A is the latest block at the first observation, in this run of the service, that has the root and the local result of the epoch without the commitment of the node. G is the response budget of the root tournament, which the WARN gives in `response_budget`. It is the margin that the node allows for its root join to land. The WARN is not final: a join later than its margin can land after it. In reader mode, and while the application is `FAILED`, the WARN comes at the first observation of the rival. Under `FAILED` the node sends no root join, and the WARN compares the rival with the stored local result. The WARN does not come for a root whose winner has the local final state. The service withholds this WARN when the root finishes without a winner. The order holds when the root observation of the node covers the join. If that observation fails and the chosen result comes from the accept or from a stored winner, `DIVERGED` can come first, and the INFO and the WARN do not come for that root. |
| `epoch_claim_lost` | ERROR | Compare the local declared result with the chosen chain result. Check the stage, first possible acceptance block and any accept evidence. If the stage is open, the guardian must foreclose before acceptance. If the chain has accepted, inspect the accepted result and the affected inputs and outputs. |
| `stopped_claim_accepted` | ERROR | A different result was accepted for a stopped computation. Inspect the acceptance transaction and the inputs that lost refund eligibility. |
| `inputs_before_scan_start` | ERROR | The EVM Reader refused the application before its first scan: its InputBox holds inputs of it before the scan start block. The node stores no epoch of the application, so the epoch reads find none. For PRT, the node does not compute, join or defend its tournaments; the PRT service reports the end of each join clock while the application is enabled. See [Respond to operational signals](transaction-delivery.md#respond-to-operational-signals). |
| `claim_result_diverged` | ERROR | The independent A/Q observer found a different result for a window without a local epoch row. Check the window, stage or accept, and the corresponding transaction. |
| `ior_foreclosure_provisional` | WARN | Foreclosure appeared in the selected provisional view. Check the application's foreclosure transaction and watch for later acceptance evidence. The node continues to observe the epoch. |
| Waiting to classify foreclosed epochs | WARN | Read the `cause`, foreclosure block, observed head and input and consensus coverage. The report is rate limited. The next INFO reports new flags or that classification is up to date. |
| `dave_seal_acceptance_conflict` or `dave_seal_evidence_conflict` | ERROR | A seal conflicts with saved evidence and the seal cursor stays at its previous block. Check the reported block, epoch or transaction, and restore a coherent endpoint. If the saved evidence is invalid, re-ingest into a fresh database. Re-enabling preserves `CORRUPTED`. |
| `prt_outputs_validator_wait` | WARN | Before a stage or an accept, the outputs validator of the application was not the registered DaveConsensus at the action block, or the node could not read it. The action waits, and the node reads the field again in a later pass. The line gives the `action`, the `epoch`, the `registered_consensus` and the `outputs_validator` that the node read. When the read failed, that value is zero and `error` gives the cause. When the field reads the registered DaveConsensus again, the action continues. A change of the field does not cancel a stage or an accept that the node sent. While that transaction waits, the node does not send it again, and other ordinary work can use its nonce, as for each sent action with no deadline that waits. The defense, the root join of a stored epoch and bond recovery continue. Read the `consensus_address` registration ERROR of the EVM Reader and keep the application registered and enabled. The report comes at most once in 30 seconds for one action, epoch and address read. |

Use `condition` as the alert key when it is available. The rival WARN
names the lowest rival commitment hash in the observed root. Its
`commitment` is the rival, and the corresponding INFO gives the
observation block. The `join_close_block` is exclusive.

The foreclosure wait causes are `foreclosure_missing`,
`foreclosure_ahead_of_observation`, `application_disabled`,
`application_health`, `observation_policy`, `deployment_admission`,
`input_coverage` and `consensus_coverage`. For coverage waits, check the
reader and the consensus observer through the foreclosure block. For
admission waits, check enablement, health, deployment and the configured
observation policy. A missing or uncertified foreclosure event is retried
from the saved cursor.

A claim loss records the chosen result and can escalate the application to
`DIVERGED`. Its acceptance block can be absent at the time of the verdict.
The time from an alert to acceptance depends on the selected block and on
the contract state. Compatible A/Q stage evidence can move before acceptance
with `safe` or `latest`. Stored observations can require a database rebuild
after a reorganization.

For Dave, the protected staging view supplies the acceptance clock. A
different Dave winner can cause a divergence alarm after foreclosure. A
party can cause this alarm by paying for tournament actions. Bond work has
its own observation and recovery paths.

## Upgrade a node or client

Create a fresh database and re-ingest chain history for this pre-release.
The initial migration changed and still uses version 1. `db check-version`
checks the version marker and can accept an earlier schema with that marker.
An earlier schema can reject Dave acceptance with an empty submission. An
older submission locator can refer to a different commitment with the same
final state. Rebuild the database to apply the new rule to historical joins.

- Replace `CLAIM_REJECTED` with `CLAIM_LOST`, and read `foreclosed` in place
  of `CLAIM_FORECLOSED`. A filter with a removed status returns `-32602`.
- Replace `claim_transaction_hash` with the transaction for the evidence
  that you need. The new fields give the block and transaction of the first
  equal submission, the stage and the acceptance. Use `chain_machine_hash`
  and `chain_outputs_root` for the chosen chain result.
- Update the expected status sequence by consensus. In particular, Quorum
  records the first equal vote from any validator. Dave records the first join
  of the exact local commitment from any sender. The Dave stage fields are
  null in this release.
- Read `outputs_executable` for local proof eligibility and refresh each
  epoch for the fields that your client uses.
