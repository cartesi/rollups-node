# PRT dispute monitoring

For a dispute storage ERROR, see [PRT dispute storage operations](prt-dispute-store-operations.md).

The PRT service can join and defend a Dave tournament when transaction
submission is enabled. It reads the epoch from the configured observation
policy. Before a send, it checks the tournament at the current action block.
A reader reports the same observed progress without starting a defense.

Use `cartesi_getEpoch` to get the root tournament address and the local
commitment. Check the commitment with `cartesi_getCommitment`. A different
commitment can have the same final machine state. The node can defend an
exact local commitment that any account joined. A join alone gives no reason
for the guardian to foreclose.

| Log condition | Evidence and action |
| --- | --- |
| `prt_root_join_clock_use` or `prt_root_join_late` | The INFO comes one time for each root join of the local commitment, when the observer records the join. `clock_use` is the number of blocks from `start_block` to `join_block`. `clock_rest` is the part of `allowance` that the commitment keeps for the full dispute. `join_close_block` is the block at which the root join window closes. The WARN comes while the root is sealed in the policy view, its join window is open, the local commitment has not joined at the latest block and `clock_use` is more than `expected_use`. `first_observed_latest_block` is the latest block of the first observer pass that showed the root sealed in the policy view. The node cannot join before that pass. When the block of the policy (`finalized` or `safe`) moves in steps, that pass can come some blocks after `start_block`. `expected_use` is the number of blocks from `start_block` to `first_observed_latest_block`, plus `response_budget`. The service keeps `first_observed_latest_block` in memory only for a seal that replaces a seal that the service saw before, or for the first seal of an application whose deployment the service saw without code at the policy block. Thus the WARN has no `first_observed_latest_block` for the first seal after a start of the service, for the first seal of an application registered after its deployment shows in the policy view, or after a period in which the application was disabled, `FAILED`, `CORRUPTED` or `DIVERGED`. Then `expected_use` is the finality distance (`latest_block` minus `observation_block`) plus `response_budget`. In that case, when the block of the policy moves in steps, the first WARN of the root can come before the node can join. The first WARN comes at the first observer pass that finds this condition, also after a restart. Then a WARN comes every 10 minutes for each application and root while the condition continues. While the local result of the epoch is not ready, the WARN gives a null `commitment`. The WARN is not final: a late join can still land, but it gives the node less clock for the full dispute. Check the signer balance, the provider, the pending join transaction and the local result of the epoch. Neither signal comes when transaction submission is disabled. The WARN does not come for a foreclosed, disabled, `FAILED`, `CORRUPTED` or `DIVERGED` application. It also does not come for an epoch after the stop epoch, or for a sealed epoch that the EVM Reader has not stored yet. Without `first_observed_latest_block`, if the observation head stops less than `response_budget` blocks after `start_block` while the chain continues, `expected_use` grows with `clock_use` and the WARN does not come. |
| `prt_equal_final_state_rival_joined` | An observed join has the local final state and a different commitment. Read the two commitments and the join block and transaction. |
| `prt_different_final_state_joined` | The observer logs one INFO per rival commitment while the service runs. After a restart it can log the commitment of an unsettled epoch again. Check the join block and transaction. |
| `prt_rival_without_node_join` | Check that the node's commitment joined before the exclusive close. See [Epoch settlement monitoring](epoch-settlement.md#monitoring). While the application is `FAILED`, the node sends no root join, and the WARN comes at the first observation of the rival. |
| `prt_dispute_budget_missed` or `prt_replay_deadline` | Check the affected match and its deadline. The estimated preparation or publication time can exceed the remaining time. The preparation log gives the snapshot load, prefix replay and disputed input times. |
| `prt_replay_failed` | The private preparation failed. Read the error and the remaining time before the deadline. The planner can retry. |
| `prt_replay_slot_blocked` | PRT waits for confirmation that the previous emulator exited. Check the machine process and the affected deadline. |
| `prt_replay_queued` | Another preparation uses the replay slot. Check both tournament addresses and the latest block for useful preparation. |
| `prt_machine_interior_check_failed` | The optional interior check failed. Inspect the machine and the reported tournament. |
| `prt_defense_stopped` or `prt_disabled_open_bond` | The application no longer permits new defense moves. A pending transaction can still land, and the bond remains on chain. |
| `dave_stage_evidence_incomplete` | The EVM Reader could not verify the stage locator. It tries the stage read again in a later pass. It does not try again for a `CORRUPTED` application, or for a foreclosed application whose input and seal coverage reached the foreclosure block. In these cases, the WARN does not come again. While the EVM Reader reads a `REGISTRATION` mismatch for the application, it does not try the stage read and the WARN does not come. The mismatch ERROR has `kind` `REGISTRATION` and `result` `MISMATCH`. Check the application and the evidence error. |
| `dave_stage_lock_timeout` | A database lock delayed a stage write. The EVM Reader tries the stage again in a later pass, except in the cases of `dave_stage_evidence_incomplete`. Input and seal reads can continue. |
| `prt_tournament_evidence_incomplete` | The observer could not verify a dispute path. Check the reported cause, last covered block and clock when available. A provider error can delay a required move. |
| `prt_pending_priority_released` | Untimed work can resume after the pending nonce is mined or the deadline passes. `prt_pending_priority_receipt` reports inclusion or revert when the observer finds a canonical receipt for the known attempt. |
| `prt_pending_priority_replaced` | The sender tried a timed replacement on the same nonce. Check the two deadlines and the sender reply. |
| `prt_defense_pending` or `prt_defense_waiting_for_nonce` | Check the pending transaction and its clock. If a different timed action is waiting, check both deadlines and the provider's reply. |
| `prt_dispute_inactive` | Planning stopped for an application. The line gives the last checked match clock. Read the current application status and chain state. |
| `prt_child_opening_conflict` | The local opening differs from a new calculation. Restore the previous node binary and emulator. Check the two roots, withheld moves and deadline. `prt_child_opening_replay_pending` reports the wait. `prt_child_opening_confirmed` reports that a replay confirmed the retained opening. |
| `prt_dispute_publication_refused` | Check the fee and other publication limits in the error, the nonce and the match deadline. When a zero-fee estimate shows that the balance cannot pay a move, the node logs `prt_dispute_insufficient_funds` instead. |
| `prt_dispute_insufficient_funds` | Check the signer, balance and required amount before the reported deadline. It also follows a refused real-fee gas estimate of a move; the error then names `funding after a refused real-fee gas estimate`. |
| `prt_commitment_lost` | Read the tournament, `tournament_level`, match, loss cause and event. The error repeats every 30 seconds while the root is undecided and the observer has confirmed neither acceptance nor foreclosure. A confirmed acceptance or foreclosure produces one INFO record with `historical=true`. Check whether a commitment with the same final state still competes. The join close gives a lower bound for acceptance. Read the current chain view before guardian action. |
| `prt_root_no_winner` | The root finished without a winner. The epoch cannot be accepted and no later epoch can settle. Only foreclosure by the guardian ends this state. The error repeats until then. |
| `prt_lost_epoch_waiting_for_stage`, `prt_lost_epoch_staged` or `stop_epoch_result_differs` | The root chose a different result. Check current chain state and ask the guardian to foreclose if acceptance can still be prevented. After a stage, `acceptance_from_contract_block` gives the end of the staging period. `acceptance_observed_eligible_block` gives an observation block at which the period or sentry agreement permits acceptance. The error repeats up to the observed acceptance or foreclosure. |
| `prt_winner_waiting_for_stage` or `prt_stage_waiting_for_accept` | The first report is INFO. Later reports are WARN. Check the winner, the observed stage, expiry of the staging period and sentry agreement. |
| `prt_foreclosed_live_match` | Check the live match and its legal ending call. Any address can send that call. The contract can reimburse its gas from bonds up to a cap. |

While the application is `FAILED`, some of these signals do not come, and
the epoch status in JSON-RPC can be stale. See
[PRT signals while the application is FAILED](execution-parameters.md#prt-signals-while-the-application-is-failed)
for the signals that come and the JSON-RPC reads for the others.

The node does not defend a PRT application that the EVM Reader refused for
`inputs_before_scan_start`. It stores no epoch of that application, so it has
no commitment to join or defend. See
[Respond to operational signals](transaction-delivery.md#respond-to-operational-signals).

The PRT process runs a Cartesi Machine for private replay and step proofs.
Use the same emulator binary and libraries as the Advancer. For a separate
PRT container, make the application templates and snapshots available at
the same paths. The mounts can be read-only. Use an init process and allow
memory for replay and proof preparation. A preparation has no time limit of
its own. See [PRT defense of long inputs](execution-parameters.md#prt-defense-of-long-inputs)
for the requests that have a limit and the events that end a preparation.

One replay process does the preparations of all PRT applications of the
node, one preparation at a time. While it runs one, another preparation logs
`prt_replay_queued` with its own `latest_useful_head` and `deadline_block`, and
with the tournament that has the replay slot. The WARN does not give the
deadline of the running preparation. Read it in the alerts of that tournament.
The worker without a machine, which reads stored trees, logs the same WARN for
its own work. A preparation that failed two times in sequence does not take the
slot from a running one. It waits until the slot is free. If
`prt_replay_queued` repeats for a tournament near its deadline, look for
database errors and for `prt_replay_failed` of that tournament. Then compare
the two deadlines.

The input reads of a preparation from PostgreSQL have no time limit of their
own. A read that does not return holds the replay slot. During the replay of
earlier inputs, it also holds the machine. It stops when an event ends the
preparation or when the operating system closes the connection. Each read
returns one input. The InputBox of the contracts that the node uses limits an
encoded input to 2^16 bytes (64 KiB), so the largest payload is 65,216 bytes.

A preparation tries the same snapshot again after a load failure. It uses an
earlier snapshot only when the snapshot directory is missing. Thus an image
that does not load stops each preparation that selects it. Do the action of
the loader ERROR. For a different root, move the image out of the snapshot
area of the Advancer volume. For another cause, check the mount, the
permissions and `load_deadline` on the host first. See
[Diagnose a load or publication failure](snapshots.md#diagnose-a-load-or-publication-failure).

The WARN `PRT cannot join tournament` gives the refusal reason. It reports
`deadline=unknown` if the publisher cannot verify the join clock. A refusal
can occur before it reads the descriptor, or after it finds invalid
geometry or clock data. Read the root tournament on-chain to find its close.

Include the read limit for each join, bond recovery and defense path in
publication estimates. Several slow reads can occur in one pass. Include
signer, queue and inclusion delays. The estimates schedule work and give
warnings. Contracts enforce the clocks.

A defense read that reaches its limit gives the WARN
`prt_tournament_evidence_incomplete` with `cause=path_timeout`.

Keep the same database, node binary and emulator while a dispute is active.
PRT retains the verified child opening after a conflict. It retries the
replay with increasing delays up to eight polling intervals.

When a read cannot confirm whether a pending defense or root join is still
eligible, a freshly eligible defense or join can take its nonce only if its
deadline is earlier. An equal or later deadline waits. When the pending
defense is stale, or a local stop or disable prevents the action, any freshly
eligible timed defense or join can take the nonce. Untimed work waits until
the nonce is mined or the deadline passes. If another account has already
joined the exact root, the sender can cancel the obsolete root join.
The priority uses process memory. A restart loses that priority. The
transaction can still be pending on the network.

For a paused clock, read `remaining_allowance_blocks` and
`opponent_deadline_block` together. The reported deadline for that clock
assumes that the opponent uses its full remaining time.

A zero staging period or sentry agreement can permit acceptance in the
staging block. A node that observes finalized blocks can first see the stage
after acceptance. Check the current contract state and the epoch's
`accepted_at_block` before asking the guardian to act.

For epoch evidence and local proof eligibility, see
[Epoch settlement](epoch-settlement.md).

## Publisher reads

`CARTESI_PRT_DISPUTE_READ_TIMEOUT` is a positive time in seconds. The default is
30 seconds and has no measurements from a live RPC provider. It limits each
defense read and each ordinary join or bond recovery read. The poll interval
starts the next pass, and a finished dispute preparation can start one earlier.
One pass can perform several reads.

The WARN `PRT root join read timed out` gives the epoch, elapsed time and
`join_close_block` when the attempt verified the clock. Repeated timeouts can
leave a join unresolved until its clock closes.

The observer logs `prt_root_join_window_closed` at ERROR level when the
policy view at or after the exclusive close proves the exact eligible local
commitment absent. It checks the epoch that is sealed in its policy view.
If the observer has no view at or after the close and before that epoch's
acceptance, it gives no closure ERROR for the epoch. A different accepted
result then gives `epoch_claim_lost`. A confirmed foreclosure before the
close is an exception.
A false foreclosure predicate is sufficient under the premise that application
execution preserves the foreclosure state. If the predicate is true, the
observer verifies the recorded event before it decides its order relative to
the close. A restart can report the same closure again. If a read fails or
the foreclosure evidence conflicts with the policy view, the observer logs
`prt_root_join_window_unknown` at WARN level, at most one time in 30 seconds
for the epoch.
