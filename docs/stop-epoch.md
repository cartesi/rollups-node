# Machine stop and foreclosure

An input can leave the application machine in a fixed state. The reasons are a guest exception, a machine halt,
a machine cycle overflow, and an unexpected yield. The node records the input and its terminal state. It then
records later inputs as `NOT_EXECUTED`. These inputs have the same machine hash and add no outputs or reports.

Read `machine_stop` in the application JSON-RPC object for the kind, epoch index, and input index of the
original stop. It stays visible if the application becomes `DIVERGED` or is foreclosed. Read `machine_stopped`
in an epoch to see if its state is fixed by a stop in that epoch or an earlier epoch. The application
`processed_inputs` field and `cartesi_getProcessedInputCount` include `NOT_EXECUTED`. Machine replay ends
at the original stop input.

The contracts accept only an epoch result that ends at a manual `RX_ACCEPTED` yield. The true terminal result
cannot settle. In Authority and Quorum, this node sends no claim or vote for a terminal result. In Dave, it
joins the sealed stop epoch with its true commitment when claim submission is enabled. It withholds stage and
accept for the stopped result, including when the epoch status is
`CLAIM_SUBMITTED` or `CLAIM_WON`. The chain can stage or accept a
different result. The same setting controls all PRT claim submission. A join costs gas. The signer can lose its bond if
the commitment loses. The PRT service checks the root start state before it joins. It defends
the matching commitment with the same clock and evidence checks as a healthy epoch.

## Operator signals

| Condition | Meaning and action |
| --- | --- |
| `application_machine_stopped` | The advancer stored the stop. Ask the guardian to foreclose before a different result is accepted. For Dave, the record gives the stored join-close block when available. |
| `inputs_not_executed` | One batch committed. Read its input range, epoch indexes, and stop input. The node uses the stored terminal proof for these inputs. |
| `prt_different_final_state_joined` | PRT: the PRT service logs one INFO for each joined commitment with another final state, one time while the service runs, at the level of a new input or a match advance. It keeps the list in memory only. After a restart of the service, it logs one INFO again for each such commitment of an epoch that is not settled. |
| `prt_rival_without_node_join` | When a joined commitment has another final state and the commitment of the node is not joined, the PRT service also logs one WARN for that root, one time while the service runs, for an application that is not foreclosed. The WARN gives the block at which the join window closes and tells that the guardian must foreclose before the accept if the node does not join. When the node sends transactions, the WARN comes only when a root observation at or after the block A + G has no commitment of the node. A is the latest block at the first observation, in this run of the service, that has the root and the local result of the epoch without the commitment of the node. G is the response budget of the root tournament, which the WARN gives in `response_budget`. It is the margin that the node allows for its root join to land. The WARN is not final: a join later than its margin can land after it. In reader mode, and while the application is `FAILED`, the WARN comes at the first observation of the rival. Under `FAILED` the node sends no root join, and the WARN compares the rival with the stored local result. The WARN does not come for a root whose winner has the local final state. The service withholds this WARN when the root finishes without a winner. The order holds when the root observation of the node covers the join. There is one more case when the node sends transactions: if the first observation is closer than G to the end of the root tournament, a rival can win before the block A + G. `DIVERGED` then comes first, and the WARN does not come for that root. If that observation fails and the chosen result comes from the accept or from a stored winner, `DIVERGED` can come first, and the INFO and the WARN do not come for that root. See [Epoch settlement monitoring](epoch-settlement.md#monitoring). |
| `prt_match_defense_unavailable` | A match is active, and this node sends no dispute moves for its tournament. A different result can win the root. If that result can be accepted, the guardian must foreclose before acceptance. |
| `stop_epoch_won` | A root winner has the true terminal state. The root is finished and the true result has no settlement clock. The notice repeats on observed visits until the guardian forecloses or observation stops. |
| `stop_epoch_result_differs` | A different Dave result was observed. Read the observation and clock fields. If the result is staged, check the first block for acceptance and the sentry agreement. |
| `stop_epoch_false_result_accepted` | Dave accepted a different result. Check the acceptance block and transaction. The covered inputs are finalized and their refunds are unavailable. |
| Divergent Authority or Quorum claim | Check the stage or acceptance block and the accept threshold. The per-window Quorum vote diagnostic can appear before the stage. The first ERROR for a foreign Quorum result can follow a stage or an acceptance. |

A zero staging period permits acceptance in the stage block. In Dave, unanimity among configured sentries
can also permit acceptance before the staging period ends. The observation policy and lag affect when the
node reports an event. Check current chain state. The staging period alone gives no guaranteed reaction time.

Set `CARTESI_AUTH_*` to the guardian wallet and run `cartesi-rollups-cli foreclose <application>`.
The guardian can also send `IApplication.foreclose()`.
Check `foreclose_block` in the application JSON-RPC object after observation at the selected block policy.

Foreclosure prevents a later stage or acceptance. It preserves results that were accepted before foreclosure.
A prior acceptance finalizes the inputs that the result covers. Their refunds are unavailable.
