# Application execution parameters

Execution limits describe how a correct application works. The application
developer measures input and inspect requests with data that covers the
normal range of work. The application owner uses those measurements to
select the limits. The operator sets the values. The operator adds a margin
for the hardware and the load of the node.

For an input, measure both the elapsed time and the number of machine cycles
(mcycles). Time depends on the host. Machine cycles describe guest work.
Take measurements on the slowest host that must run the application. For
Permissionless Refereed Tournaments (PRT), also check that the node can
compute the epoch and join the tournament before the join window closes.

A local limit controls the work of this node. The contracts use their own
result rules and clocks.

## Advance

| Parameter | Unit and default | How to select the value and what it does |
| --- | --- | --- |
| `advance_max_deadline` | Duration. Default `0s` for all consensus types. | Use zero to run without a total time limit on an input. Select a positive value that allows enough time for normal work. An input that reaches this limit leaves the application in `FAILED`. A positive duration can be more than 24 hours. |
| `advance_max_cycles` | Mcycles. Default 0. | Set a positive value if the developer knows the maximum work of a normal input. Zero uses the machine limit of `2^48 − 1` mcycles. If a shorter local limit stops the input, the application goes to `FAILED`. A machine overflow at the protocol limit is a terminal execution result. |
| `advance_inc_cycles` | Mcycles per increment. Default `4,194,304` (`2^22`). | Each emulator call uses the smaller of two values. These are this limit and the mcycles that remain for the input. For a PRT application, each call has at most 256 sampling periods, that is `2^(s − 12)` mcycles for the root log2step `s`. This limit also applies when the Advancer or the machine tool replays completed inputs. It does not apply when a PRT dispute preparation replays these inputs. Keep the default unless measurements show that a different increment is necessary. When the machine reaches the increment target, the next increment starts. |
| `advance_inc_deadline` | Duration per emulator increment. Default 10 s. The PRT default is 60 s. | This deadline limits each emulator run call. In PRT, each call executes the guest and can also collect state hashes. Measure the longest call with the selected increment. Add time for the host load. If a call times out, the advance fails. This deadline also applies when the total time limit is zero. |

While an input runs, the Advancer keeps all the outputs and reports of that input in memory. The Advancer writes the result to the database after the input ends. The node keeps a maximum of 2 MiB for one output or report. An input can make a maximum of 65,536 outputs and 65,536 reports. An input that makes more items leaves the application in `FAILED`. The node has no limit on the total size of these items.

With the maximum number and size of items, one input uses approximately 256 GiB of memory. In PRT, the node also keeps one 32-byte state hash for each `2^24` mcycles of the input. At the machine limit of `2^48 − 1` mcycles, these hashes use approximately 512 MiB. This memory is in the Advancer process. In a standalone node, the Advancer is part of the node process.

A positive `advance_max_deadline`, or an `advance_max_cycles` value below the machine limit, stops an input when the input reaches that limit. The input then collects no more outputs, reports or state hashes. These parameters do not set a memory limit, and the maximums above stay the upper limits. When you measure normal work, also record the `outputs` and `reports` values of the `Processing input finished` log message.

When the Advancer loads parameters with a positive `advance_max_deadline`
or a positive `advance_max_cycles` below the machine limit, it logs a WARN
with `condition=advance_execution_limit_configured`. It logs the WARN each
time it creates an instance with such a limit, also on a retry.

The Advancer logs when each input starts and finishes. While an input runs,
it logs the elapsed time one time each minute. For this message, set the
log level to INFO and look for `Application input advance is still running`.
See [PRT alerts](#prt-alerts) for the join-close block of a sealed epoch.

## Inspect and runtime operations

| Parameter | Unit and default | How to select the value and what it does |
| --- | --- | --- |
| `inspect_max_deadline` | Duration. Default 180 s. | Set the execution time limit from measurements of valid inspect requests. The request fails when this deadline expires. The node has more time to encode and send the HTTP response. See [HTTP time limits](http-posture.md). |
| `inspect_max_cycles` | Mcycles. Default 0. | Measure the work of valid inspect requests. Zero uses the machine cycle span. A smaller value limits the mcycles of one request. A request fails if it reaches this limit before it produces a result. |
| `inspect_inc_cycles` | Mcycles per increment. Default `4,194,304` (`2^22`). | Use the default for a new application. The value controls how many mcycles the node requests in one inspect call. When the machine reaches the increment target, the next increment starts. |
| `inspect_inc_deadline` | Duration per emulator increment. Default 10 s. | Measure the longest inspect call at the selected increment. If a call times out, the request fails. |
| `load_deadline` | Duration. Default 300 s. | Measure template and snapshot loads on the storage that the node uses. Select the value from these measurements. It also limits state and proof reads that use the same time budget. A load or a verification that takes more time than this value fails. The node cannot continue with that instance. |
| `store_deadline` | Duration. Default 180 s. | Measure the time to store a snapshot when the host has its normal load. Add time for the expected data size and storage speed. A failure to store a required snapshot stops that instance. See [Machine snapshots](snapshots.md). |
| `fast_deadline` | Duration per short backend operation. Default 5 s. | Keep the default unless measurements of machine control and reads show a need to change it. These operations send a Cartesi Machine I/O (CMIO) request, read machine memory, fork the machine and request a shutdown. An operation that times out returns an error to its caller. |
| `max_concurrent_inspects` | Number of requests per application. Default 10. | Set the maximum number of inspect forks that can run at the same time. Use the host memory and the response latency to select the value. When all slots are in use, a new request waits for a slot. If no slot becomes free before the request deadline, the request fails. |

Inspect runs on a private fork of the machine state. Its parameters set local
service limits for interactive requests. They have no effect on the
consensus result of an input. The load, store and fast deadlines protect
local machine operations. They do not set a protocol clock.

For `snapshot_gap_inputs` and its default for each consensus type, see
[Machine snapshots](snapshots.md#set-the-interval).

## Apply the limits

Use `cartesi-rollups-cli app execution-parameters list APP` to read the stored
parameters. Use `set` to change one value.

```sh
cartesi-rollups-cli app execution-parameters set APP advance_max_deadline 30m
```

The CLI accepts duration strings such as `30m` and `0s` in `set`.
Parameter files for deployment, registration and `execution-parameters load`
use hexadecimal strings for durations in nanoseconds and for cycle counts.
Use `execution-parameters dump` to get a complete file. In a complete file,
use `"advance_max_deadline": "0x0"` for an input without a total time limit.
The JSON-RPC method `cartesi_getApplication` returns the stored value as a
hexadecimal duration in nanoseconds.

The command `load` replaces all stored values. An omitted, null or empty
`advance_max_deadline` or `advance_max_cycles` becomes zero and removes the
limit. Start from the output of `dump`.

If you register an application without a parameter file, the node uses the
default values. If the database already has a positive value, the node
continues to use it until you change it. A database made with the previous
initial schema defaults to 180 s for all consensus types, including PRT.
It also refuses zero. The new default requires a database made with the
new initial schema.

An Advancer instance keeps the parameters that it loaded. Stop and start
the Advancer to load new values for an active instance. For a `FAILED`
application, follow [the recovery procedure](#respond-to-a-limit-failure).

## Warning for long PRT inputs

Dave sizes the dispute clocks for inputs inside its per-input compute
contract. The contracts do not enforce this contract: the application
developer must keep each input inside it. A dispute response that needs
states inside an input loads the last snapshot before that input. It
replays the inputs from that snapshot to the disputed input. Then it runs
the disputed input without hash collection to the start of the group of
states that the response needs, and it collects the hashes of that group.
Dave halves the 300 s response budget of its canonical tables for
hardware slack, so this work must fit in 150 s.

For a PRT application, the Advancer adds the advance times of the inputs
after the last confirmed snapshot, with the input that runs now. When the
sum is more than 150 s, it logs one WARN with
`condition=prt_long_input_window`. The WARN can come while the input
runs. It gives the application name and address, the epoch, the input,
`input_running`, `window_inputs`, `advance_time`, `limit`,
`snapshot_gap_inputs` and `sum_partial`. The next confirmed snapshot, at
the snapshot interval or at the end of an epoch, starts a new sum. The
limit is fixed in the node. No parameter changes it.

The WARN does not change the application status or the admission of
inputs, and it does not stop the advance. Authority and Quorum
applications do not get it.

How to read the WARN:

- `index` is the input at which the sum passed the limit. It is not
  always the longest input.
- With `input_running=true`, the WARN came while that input ran, and
  `advance_time` is only just above `limit`. The node does not log the
  final sum. The timestamps of the `Processing input` and
  `Processing input finished` messages give the time of each input.
- `limit` uses the Go duration format: 150 s prints as `2m30s`.

What the sum measures:

- The advance time of each input on this host, with the hash collection
  that PRT uses.
- Only the inputs that this machine instance executed. The node starts a
  new machine instance after a restart, and when an application becomes
  executable again, for example when you enable it again. Before the new
  instance advances an input, it replays the inputs after the last
  snapshot. The Advancer does not measure this replay. The sum is then
  partial until the next confirmed snapshot, and the WARN has
  `sum_partial=true`. If the last snapshot is at the last processed
  input, the instance replays no input and the sum is complete.

The sum is an estimate of the work of one dispute response. It is not
exact.

These differences make the dispute work shorter than the sum, so the WARN
can come early:

- The Advancer collects state hashes during all of each input. The
  dispute replays the earlier inputs without hash collection. On one Dave
  stress workload and one host, a run with hash collection took about 1.7
  to 3.2 times as long as a run without it. The factor depends on the
  application.
- The sum includes the time of a rejected input, but the dispute replay
  does not execute a rejected input again before the disputed input. The
  time of such a rejected input can make the WARN come early, never late.
- The time includes the copy of the machine and the state proofs of each
  input.

These differences make the dispute work longer than the sum, so the WARN
can come late or not come:

- The snapshot load. `load_deadline` is 300 s by default, so a slow load
  alone can use more than 150 s.
- A cold replay in a different emulator process.
- A missing snapshot directory. The dispute then starts from an earlier
  snapshot or from the template. A snapshot that does not load or that
  has a different root stops the preparation.
- Less CPU and a queue. The dispute runs at the same time as the
  Advancer. One replay machine does the disputes of all PRT applications
  of the node, one preparation at a time, so a preparation can wait for
  another one.
- A rejected disputed input. Each preparation that positions the machine
  after its rejection, for a child span or for the leaf step, loads the
  snapshot and replays the inputs two times.
- The response that seals a match also needs the last state on which the
  two sides agree. If the first different state starts a group of 64
  states, that agreed state is in the previous group. The node then
  prepares the machine two times in the same response. If the disputed
  input is the first input after a snapshot, the second preparation
  starts from the snapshot before it, and it replays the previous window
  and all of the previous input. The rival can choose this position.
- A partial sum. The inputs that the instance replayed without a
  measurement are not in the sum, so the sum can stay below the limit and
  no WARN comes.
- A slower host. Another operator that defends the same application can
  need more time.
- Blocks that come faster than the block time that the deployment
  assumed. The contracts keep the response budget in blocks. The Dave
  deployment assumes 12 s for Ethereum, Sepolia and the devnet chain IDs
  31337 and 13370. It assumes 2 s for OP Mainnet, Base, OP Sepolia and
  Base Sepolia. On a devnet that makes one block each second, the budget
  is 25 s. The limit of the WARN stays 150 s there.

The other 150 s of the response budget are the margin for a slower host.
The polling interval, the signature and the inclusion of the response
transaction also use this margin.

Each response has its own budget. In one descent through the two
tournament levels, these responses of this node can replay the window:
three or four root responses, one or two inner-match responses (more
after a restart) and the leaf proof, each with the response budget `G`,
and the inner join, with the commitment budget `T` plus `G`. Each new
rival starts a new match. A response that takes more than its budget
uses the extra time from the reserve `C` of the clock of this node. `C`
is one reserve for the root dispute of an epoch and all of its inner
tournaments, and it does not refill. Outages, restarts and censorship
also use it. `C` is one week on a mainnet (Ethereum, OP Mainnet and
Base), 8 hours on a testnet and zero on a devnet. The
`Dispute preparation` INFO messages give the time of each phase
(`snapshot_load`, `prefix_replay`, `disputed_input`) on this host.

If the WARN comes, measure the inputs, make them faster, or lower
`snapshot_gap_inputs` so that a dispute replays fewer inputs. If
`window_inputs` is 1, one input alone passes the limit, and a smaller
interval does not help. Each snapshot is a full image, so a smaller
interval uses more disk space (see [Snapshots](snapshots.md)). Lower the
interval only as much as the measurements require. An epoch keeps the
interval that the Advancer read when it started the first input of the
epoch, so a new interval applies to the epochs whose first input the
Advancer starts after the change. You do not have to restart the
Advancer. A dispute of an epoch uses the snapshots of that epoch first.
The Advancer can execute the inputs of an epoch before the epoch seals,
so in PRT the epoch that is open at the change can keep the old
interval. That epoch seals at least one root allowance after the
previous seal, and its tournament continues for at least one root
allowance after its own seal. So disputes can replay the old windows
until that tournament ends, which can be more than two weeks after the
change on Ethereum. The WARN shows the interval of its epoch. Else
accept the risk that a dispute response exceeds its budget.

## Stop a long input

The Advancer executes applications in sequence. One long input delays the
advance of all applications on that node. It can also delay the next check
of the Advancer for a disabled application or for new parameters. Other
services have their own work loops.

With the default time limit of zero, a guest loop can run to the machine
cycle limit. Short measurements on one development host extrapolate to
approximately 58 hours to 7 days in Authority and Quorum. In PRT, with
hash collection, the range is 63 hours to 7.3 days.

Any input sender can cause long execution in an application that accepts
the input. While the Advancer runs that input, the node cannot finish
the incomplete epochs of its other PRT applications. If a join window
closes first, a false commitment can win without opposition from this
node. A late local result can also leave too little time for the guardian
to act on a staged claim in any consensus type.

Set limits from measurements for every application on a shared node. A
limit applies to one input. A series of inputs that each finish just
before the limit can still delay other applications. One input that reaches a limit can stop new root joins, stages and
accepts for the PRT application. See the [FAILED rules](#respond-to-a-limit-failure). To remove the delay that other applications cause, run the
PRT application on a node with no other applications.

### PRT defense of long inputs

The maximum input that this node can defend depends on the speed of the
host, the disputed position and the remaining tournament clock. The
worker uses one replay machine for all PRT applications. It estimates
each preparation at two blocks by default. One descent can require a
preparation for each of three or four root responses, the inner join,
one or two inner-match responses and the leaf proof. A preempted
preparation starts again from its verified boundary.

Measurements on an Apple M3 Max at load averages from 3 to 10 project
5.5 days for the end of a full input span with a busy Linux guest.
The projection is 6.5 to 6.9 days for an idle guest, 8.2 to 10.7 days
for a memory-heavy guest and 16.1 to 16.7 days for a syscall-heavy
guest. These times are for one replay. At 12 s per block, they use
about 77% to 235% of the mainnet root allowance of 7.1 days. They
exceed the mainnet match clock of 120 min. A dispute at a deep position
can expire before this node can prepare the move.

A dispute preparation is the work for one match or for one step of a child
collection, not for a whole tournament.
It has no time limit of its own. These machine requests have no time limit: a
request that runs the guest or the microarchitecture, and a root read that
hashes the pages that changed after the last root read. Register reads and
input delivery use `fast_deadline`. The machine load uses `load_deadline`. A
root read with no change after the load or after the last root read also uses
`load_deadline`.

The replay of the inputs that the Advancer completed does not use
`advance_inc_deadline`, `advance_max_deadline` or `advance_max_cycles`. The
replay checks the status and the root of each input. Thus a change of
`advance_max_deadline` or `advance_max_cycles` does not change the defense of
these inputs.

These events end a preparation. Each one stops the replay process and frees
the replay slot:

- Another preparation takes the replay slot. By the estimate, it must fit
  before its own deadline. It takes the slot when it is more urgent and cannot
  wait for the estimated end of the running preparation. It also takes the
  slot when the running preparation passed its estimate and its last useful
  block. A preparation that failed two times in sequence does not take the
  slot.
- The latest block no longer permits a move before the deadline of the
  preparation. A child collection does not end at its deadline.
- The application no longer permits dispute work, or the operator removes it.
- The move of the preparation is no longer necessary.
- Publication stops after a sender failure, or the PRT service stops. After a
  restart of the PRT service, the next preparation starts again from its
  snapshot.

`CARTESI_PRT_DISPUTE_PROOF_PREPARATION_BLOCKS` is the estimate of each
preparation in blocks. The planner adds the publication estimate. While a
preparation runs, the WARN `prt_replay_deadline` comes one time. It comes when
the latest block passes the last block that is useful for the move, or the end
of the free budget of the preparation (`free_budget_end`).

### Stop the Advancer

**Keep the application enabled.** This procedure applies to Authority,
Quorum and PRT.

1. Set a positive `advance_max_deadline`. Select a value greater than the
   time of the longest normal input. The new limit also applies when
   the Advancer replays completed inputs at startup. It does not apply when
   a PRT dispute preparation replays these inputs. See
   [PRT defense of long inputs](#prt-defense-of-long-inputs).
2. Set the grace period and stop the service as described in
   [Wait for the service to stop](#wait-for-the-service-to-stop). For a
   standalone node, stop the node. For a split deployment, stop the Advancer.
3. Start the replacement only after the previous process stops. Run one
   Advancer per database. See [Transaction delivery](transaction-delivery.md).
   The Advancer runs the incomplete input again from its start. If the
   input reaches the new limit, the node records the reason for `FAILED`.

### Wait for the service to stop

1. Set the grace period of the service manager before you stop the service.
   Allow time for the current emulator call, the machine close and up to
   30 s for inspect requests to finish. A run call can take up to
   `advance_inc_deadline` (10 s by default, 60 s in PRT). A state or proof
   read can use `load_deadline` (300 s by default), and a snapshot write
   can use `store_deadline` (180 s by default). The stop took less than
   one second in the normal cases measured on one development host.
2. Send one SIGTERM and wait, or use a service manager that does the same.
   A second signal or a forced stop of the service process alone can
   leave emulator processes running.

On restart, the Advancer replays completed inputs from the last valid
snapshot of each application, in sequence. For an application with long
normal inputs, set `snapshot_gap_inputs` to `1` with the CLI or `0x1` in
the parameter file. The new interval applies from the next epoch. A
snapshot after each completed input can prevent long replays in those
epochs. See [Machine snapshots](snapshots.md#set-the-interval).

## Respond to a limit failure

Read the log and the `reason` of the application. They show which limit
stopped the input. Review the execution with the developer.

Keep the application enabled in all consensus types. A `FAILED` application
in Authority or Quorum sends no claims. If you disable it, the EVM Reader
stops its chain reads and the claim observer stops its alerts for divergent
claims in earlier epochs. The node needs a local result to compare a claim.
There is no comparison alert for the incomplete epoch. If a claim is
staged for that epoch, the Claimer can log the WARN
`Independent claim verification is incomplete`. Its
`acceptance_from_contract_block` gives the first block for acceptance.
For Authority and Quorum, you can disable the application after the node
observes the foreclosure.

In this version, the node sends no new root join, stage or accept for any
epoch of a `FAILED` PRT application. A transaction that the node sent before the
failure can still land. The node continues eligible moves, child joins
with their bonds, cleanup calls and bond recovery for a commitment that
it computed and checked. Any party can have joined that commitment.
Cleanup can also continue for eligible roots without that commitment.
This limit ends when you clear `FAILED`. Then the node plans root joins,
stages and accepts again, as for an `OK` application.

The ERROR `PRT protection stopped` with cause `application status FAILED`
only names roots without that commitment. If the clock is known, the
PRT service gives the join-close block for those roots. It can report a
root that seals after the failure. This ERROR ends when the node
observes foreclosure or when you clear `FAILED`. If you disable the
application, the EVM Reader
stops its chain reads and the PRT service stops observation, alerts and
actions, including bond recovery.
Before you disable a PRT application, make sure the node has observed
foreclosure and has recovered its bonds, or that no bond is owed to its
signer. Check `bond_recovery.disposition` or the `BOND_RECOVERED` event in
`cartesi_listBondEvents`. The publication of a recovery transaction shows
only that the node sent it. The backlog WARN can continue after foreclosure.

If the application is wrong, do not clear `FAILED`. Ask the guardian to
foreclose before the contracts accept a false result. Use `join_close_block`
from the PRT alert. For a staged result, check `staged_at_block` and
`accepted_at_block` with `cartesi_getEpoch`.

If the application is correct, follow these steps.

1. Set limits that cover normal inputs, including the completed inputs
   that the node must replay from its last snapshot.
2. Run `cartesi-rollups-cli app status APP enabled` and confirm the operation.
   Use the `--yes` option when no terminal is available. The command clears
   `FAILED` also when the application is already enabled.
3. Check the WARN `Application advance uses a local execution limit` for
   the limits in use. Look for the INFO `Processing input` with the
   failed input's index. The node starts that input from its start after
   the replay.

To find the guardian, use `cartesi-rollups-cli contract app APP_ADDRESS`
or read `withdrawal_config.guardian` in `cartesi_getApplication`. If the
address is zero, the command reports that withdrawal configuration is
disabled. No one can foreclose in that case.

### PRT alerts

| Level | Message | Service | Block field |
| --- | --- | --- | --- |
| ERROR | `PRT protection stopped` | Advancer and PRT | `join_close_block` for a root without the local commitment |
| ERROR | `PRT protection deadline discovery unavailable` | Advancer and PRT | None. `clock_available=false`. |
| DEBUG, INFO or WARN | `PRT sealed epoch is not locally ready for a root join` | PRT | `join_close_block` |
| DEBUG, INFO or WARN | `PRT stop epoch is waiting for its local result` | PRT | `join_close_block` |
| WARN or ERROR | `condition=prt_failed_result_staged` | PRT | `acceptance_from_contract_block`, `acceptance_observed_eligible_block` when observed |
| WARN or ERROR | `condition=prt_failed_stage_finished` | PRT | `observation_block` |
| WARN | `condition=prt_rival_without_node_join` | PRT | `join_close_block` |

When a result is in stage for a stored epoch of an enabled application
in `FAILED`, the PRT observer reports the staged machine hash and outputs
root. It uses WARN when this pair matches the local result and the node
has verified its outputs root. It uses ERROR if the pair differs, if
there is no local result, or if the pair matches but the node has no
outputs-root verdict. For a matching invalid root it uses the separate
IOR alert. Check the local result with `cartesi_getEpoch`. The acceptance
clock gives the end of the staging period and the earlier block where
the node observed unanimous sentry agreement, when applicable.
When a checked acceptance covers the epoch or the node confirms
foreclosure, one record at the same level ends the repeated alert. See
[invalid outputs root handling](invalid-outputs-root.md).

If the service has no clock, the alert reports `clock_available=false`.
The backlog messages use the verified response budget of the root.
The grace period starts at the latest block from the first observation
of a new seal. Reader mode also tracks this block. When a first block is
unavailable or the latest read fails, the service uses the known interval
from the seal to the configured observation block. The configured block
can also show that the response budget or the join window already expired.

While the grace period is open or the observer has a known event to wait
for, the service gives one INFO per epoch with pending inputs. It uses
DEBUG when the queue is empty. The checked root tournament table gives
the response budget while the Advancer records its identity.

The service gives a WARN for a proved delay or a closed join window.
An invalid input range, an unavailable clock, or an unavailable profile
also gives a WARN with its error. A failed latest read keeps the first
observed latest block. If the error lasts 30 seconds, the WARN includes
`latest_block_error`. A change to the reported queue length alone does
not repeat a WARN before the 30-second interval.

A failed read of the current seal keeps the first observed latest block
of a root that the service already tracks. When the epoch list is
unavailable, the local result is unknown. Then no delay is proved and
the message has `epoch_status=unavailable`. A closed join window and a
latest read error that lasts 30 seconds still give a WARN. The discovery
alert gives the error of the failed read.

The backlog message gives `pending_execution_inputs`. With a positive stored
time limit, `execution_budget_ns` is that limit multiplied by the number
of pending inputs. With zero, that field is `unbounded`. This budget only
limits execution time. It gives no expected end time. A `FAILED`
application does not execute those inputs. The stop epoch message gives
`pending_fixed_state_inputs`. Later epochs are outside root join
eligibility. The service continues to report their protection state.

### PRT signals while the application is FAILED

While an enabled PRT application is `FAILED`, the node gives some of the
signals of an `OK` application. It writes no verdict. Use JSON-RPC to read the
facts that have no log. A disabled application gives none of these signals.

| Event | Log while `FAILED` | JSON-RPC read |
| --- | --- | --- |
| A root has no commitment of the node. | ERROR `PRT protection stopped`, cause `application status FAILED`, with `join_close_block`. | The status and the reason in `cartesi_getApplication`. |
| A commitment with another final state joins a root. | INFO `prt_different_final_state_joined`. WARN `prt_rival_without_node_join` at the first observation, with `join_close_block`, when the commitment of the node is not joined. Both compare with the stored local result, so they come only for an epoch with a stored local result. The failed epoch and the later epochs give no rival log. | The commitment and its final state in `cartesi_listCommitments`. |
| The commitment of the node leaves a tournament. | ERROR `prt_commitment_lost`. | `cartesi_listMatches` and `cartesi_listCommitments`. |
| The root finishes with no winner. | ERROR `prt_root_no_winner`. | The standing in `cartesi_getTournament`. |
| The root has a winner with another result, and no result is staged. | No log of its own. If the node joined and lost, the ERROR `prt_commitment_lost` tells this. | The winner in `cartesi_getTournament`. |
| A result is staged. | `prt_failed_result_staged`. For an epoch with an invalid outputs root, the IOR alert `ior_result_staged`. | `staged_at_block` in `cartesi_getEpoch`. |
| The staged result is accepted. | `prt_failed_stage_finished` with `outcome=accepted`, only if this process reported the stage. | `accepted_at_block` in `cartesi_getEpoch`. |
| A result is accepted, and this process did not report its stage. For example, the stage and the accept came while the service was stopped. | No log, except the ERROR `ior_inputs_finalized` for an epoch with an invalid outputs root. | `accepted_at_block` in `cartesi_getEpoch`. |
| A different result wins or is accepted. | No `DIVERGED` and no `CLAIM_LOST` while `FAILED`. | The epoch status in `cartesi_getEpoch` can be stale until you clear `FAILED`. |

These logs of an `OK` application do not come while it is `FAILED`:
`prt_winner_waiting_for_stage`, `prt_stage_waiting_for_accept`,
`prt_lost_epoch_waiting_for_stage`, `prt_lost_epoch_staged`,
`stop_epoch_result_differs`, `stop_epoch_won` and
`ior_winner_settlement_withheld`. A monitor for the guardian must read
`cartesi_listCommitments`, `cartesi_getTournament`, `staged_at_block` and
`accepted_at_block` for each epoch of a `FAILED` application that is not
settled.

### A sealed root without the commitment of the node

When an enabled PRT application is `FAILED` and a sealed root does not have
the commitment of the node, do these steps.

1. Read the `reason` of the application. Read `join_close_block` in the
   ERROR `PRT protection stopped` or in the WARN
   `prt_rival_without_node_join`. Read the latest block.
2. If the application is wrong, do not clear `FAILED`. Go to step 6.
3. If the application is correct and the latest block is below
   `join_close_block - 1`, follow the steps for a correct application in
   [Respond to a limit failure](#respond-to-a-limit-failure). After you
   clear `FAILED`, the node plans the root join again, as for an `OK`
   application.
4. If `cartesi_getEpoch` shows the epoch as `CLAIM_COMPUTED`, the node sends
   the join at its next PRT pass. If not, the Advancer first replays from
   the last snapshot, runs the failed input from its start and completes
   the epoch. Then the Validator calculates the commitment. The node gives
   no end time for this work. Monitor `pending_execution_inputs` and
   `execution_budget_ns` in
   `PRT sealed epoch is not locally ready for a root join`.
5. Make sure that the commitment of the node is in `cartesi_listCommitments`
   for that root in a block before `join_close_block`. The WARN
   `prt_rival_without_node_join` comes one time for each root while the
   service runs, and no log cancels it.
6. If the commitment of the node is not joined at the block
   `join_close_block`, or if you did not clear `FAILED`: for an epoch with
   a stored local result, compare `joined_final_state` with
   `local_final_state`. If the stored local result is the true result and
   no joined commitment has it, ask the guardian to foreclose before the
   accept. For an epoch with no local result, the node makes no comparison.
   Do not wait for the stage: a root with one commitment can finish at
   `join_close_block`. The accept comes after the claim staging period, or
   with no wait when every sentry agrees. `prt_failed_result_staged` gives
   `acceptance_from_contract_block`.
