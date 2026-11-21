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
| `advance_inc_cycles` | Mcycles per increment. Default `4,194,304` (`2^22`). | Each emulator call uses the smaller of two values. These are this limit and the mcycles that remain for the input. PRT hash collection can also shorten the increment. Keep the default unless measurements show that a different increment is necessary. When the machine reaches the increment target, the next increment starts. |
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

**Keep the application enabled.** This procedure applies to Authority,
Quorum and PRT.

1. Set a positive `advance_max_deadline`. Select a value greater than the
   time of the longest normal input. The new limit also applies when
   the Advancer replays completed inputs at startup.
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
| WARN | `PRT sealed epoch is not locally ready for a root join` | PRT | `join_close_block` |
| WARN or ERROR | `condition=prt_failed_result_staged` | PRT | `acceptance_from_contract_block`, `acceptance_observed_eligible_block` when observed |
| WARN or ERROR | `condition=prt_failed_stage_finished` | PRT | `observation_block` |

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
The backlog WARN gives `pending_execution_inputs`. With a positive stored
time limit, `execution_budget_ns` is that limit multiplied by the number
of pending inputs. With zero, that field is `unbounded`. This budget only
limits execution time. It gives no expected end time. A `FAILED`
application does not execute those inputs.
