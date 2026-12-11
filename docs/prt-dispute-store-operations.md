# PRT dispute storage operations

When the node reports `prt_dispute_artifact_invalid`, save the bytes before
you delete a row. Use the application ID, address, epoch, key and lowercase
SHA-256 digest from the current ERROR. The deadline in the ERROR is a block
number. A root entry sample has a payload from 2 KiB to 1 MiB. The root log2step sets its size.

Copy the applicable block to a file. Run it with `psql -X -f`. Give each
execution a new private directory made with `umask 077` and `mktemp -d`.
Pass an absolute, unused path in that directory as `backup_file`. Set each
named variable with `-v`. Use the values from the ERROR without changing the
SQL. The command checks the application address and ID together.

The command checks the CSV record count before it deletes the row. A failure
can leave a CSV for diagnosis. Check that psql exits with status 0 and prints
the confirmation after COMMIT. Start again in a new directory after a
failure. The command closes the CSV before DELETE. It does not call
`fsync`. Use a maintenance volume that meets your durability requirements.

Use a login that can set `operator_role`. The sample operation requires
SELECT on `application(id, iapplication_address)`, `epoch` and
`prt_root_entry_samples`. PostgreSQL requires UPDATE on one column of a
locked table. Give UPDATE on `epoch.updated_at` and
`prt_root_entry_samples.bundle_index`. The sample trigger rejects UPDATE.
Give DELETE only on `prt_root_entry_samples`. The operator role must not
own the tables. If PUBLIC has no default access, give the login CONNECT
and the role USAGE on `public`.

## Dispute artifact conditions

Use the guarded commands for readable data with an identified key and digest.
The node keeps a stored row that fails its check and withholds calls that need
that row. While a call needs the data, the node reports the condition again
after 30 seconds. The ERROR gives the application ID and address, epoch, full
key, attempt when applicable, deadline block and operator action.

- `prt_dispute_artifact_invalid` identifies stored data that fail a check. Use
  the section for that row. For an invalid opening or collection root, use the
  collection section.
- `prt_dispute_artifact_missing` identifies an unexpected absence. The ERROR
  gives the count and keys. For missing chunks, monitor the fill and deadline.
  For a missing join proof, use the collection section with the inventory
  digest from the ERROR.
- `prt_dispute_artifact_check_failed` means that the new calculation failed
  its check. Restore a runtime that can reproduce the verified value.

Give `observed_sha256` as 64 lowercase hexadecimal digits. For an entry sample,
opened period or join proof, the digest covers `payload`. For a chunk, it covers
`periods || span_root::bytea || end_state_hash::bytea || pg_catalog.uuid_send(session)`.
The two hashes are 32 bytes each. The session ID is 16 bytes. The command
checks the key separately. The inventory digest covers the ordered
concatenation of digests of the UTF-8 JSONB pairs `[kind,data]`. Use a new ERROR
after a schema change that changes this inventory format.

The command rejects an absent or non-absolute path, a pipe, an existing file
or symbolic link, and a path whose parent directory is absent. It keeps the
CSV in the private directory. A CSV from a failed command is for diagnosis.
After a failure, start the complete command again with a new directory and
current ERROR.

## Database storage recovery

For unreadable data, use the cause and operator action in the ERROR.
For `prt_dispute_artifact_readback_invalid`, compare the digest values.
If the digests match, keep the data and investigate the node read or check.
If the digests differ, restore the storage or switch to a verified physical
standby. If a digest is unavailable, use the read failure diagnosis.

For `prt_dispute_storage_internal_error` with an unknown cause, read the
PostgreSQL server log. For a failure identified as an index error, rebuild the
identified index with REINDEX. For unavailable storage, read the reported
SQLSTATE and check the I/O or file error in the PostgreSQL server log. For
unreadable or changed table data, restore the storage or switch to a verified
physical standby. These cases require storage recovery rather than a guarded
deletion.

Keep PostgreSQL data checksums enabled. Check `SHOW data_checksums` after a
cluster update. Keep `ignore_checksum_failure` and `zero_damaged_pages` off.

For `prt_dispute_storage_metadata_missing`, stop the node first. Switch to a
verified physical standby that still has the data, or restore the storage.
If the database stays in use, rebuild the indexes of the affected table before
writes resume. Preserve the attempt metadata for diagnosis. An operator must
never insert a missing attempt by hand.

## Wrong root entry sample

```sql
\set ON_ERROR_STOP on
\if :{?backup_file}
\setenv PRT_DISPUTE_BACKUP_FILE :backup_file
\else
\setenv PRT_DISPUTE_BACKUP_FILE ''
\endif
\set backup_path_state `case "$PRT_DISPUTE_BACKUP_FILE" in /*) if test -d "${PRT_DISPUTE_BACKUP_FILE%/*}" && test ! -e "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then printf new; fi ;; esac`
SELECT true AS backup_path_ok WHERE :'backup_path_state' = 'new'
\gset
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '2min';
SET LOCAL idle_in_transaction_session_timeout = '2min';
SET LOCAL bytea_output = 'hex';
SET LOCAL TimeZone = 'UTC';
SET LOCAL ROLE :"operator_role";
SELECT true AS locked_epoch FROM public.epoch e
JOIN public.application app ON app.id = e.application_id
WHERE e.application_id = :'app_id'::int4 AND e.index = :'epoch_index'::public.uint64
  AND '0x' || pg_catalog.encode(app.iapplication_address, 'hex') = pg_catalog.lower(:'app_address')
  AND e.status NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
FOR SHARE OF e
\gset
SELECT true AS locked_payload FROM public.prt_root_entry_samples d
  WHERE (d.application_id, d.epoch_index, d.input_index, d.bundle_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'input_index'::public.uint64, :'bundle_index'::public.uint64)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256'
FOR UPDATE OF d
\gset
COPY (
  SELECT d.* FROM public.prt_root_entry_samples d
  WHERE (d.application_id, d.epoch_index, d.input_index, d.bundle_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'input_index'::public.uint64, :'bundle_index'::public.uint64)
) TO STDOUT WITH (FORMAT csv, HEADER true)
\g :backup_file
\set saved_copy_rows :ROW_COUNT
\set file_lines `if test -f "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then wc -l < "$PRT_DISPUTE_BACKUP_FILE"; else printf 0; fi`
SELECT true AS backup_ok
WHERE :'saved_copy_rows'::bigint = 1
  AND :'file_lines'::bigint = 1 + 1
\gset
DELETE FROM public.prt_root_entry_samples d
  WHERE (d.application_id, d.epoch_index, d.input_index, d.bundle_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'input_index'::public.uint64, :'bundle_index'::public.uint64)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256'
RETURNING true AS removed
\gset
COMMIT;
\echo Committed exact guarded deletion.
\setenv PRT_DISPUTE_BACKUP_FILE
```

## Child commands

The child commands use READ COMMITTED and take locks in this order, epoch,
attempt, then payload row. Use a login that can set `operator_role`. Give the
role SELECT on `application(id, iapplication_address)`, `epoch`,
`prt_child_attempt`, `prt_child_opening`, and the tables named in the applicable
section. Give UPDATE on `epoch.updated_at` and `prt_child_attempt.attempt`.
PostgreSQL needs these column privileges to lock the rows. The remaining
UPDATE privileges are in the applicable section. The triggers reject changes
to artifact rows and the attempt key.

Each child command compares the attempt key two times in each statement
that reads `prt_child_attempt`. The first comparison lets PostgreSQL use the
index. The second uses the key in the stored row, because a damaged index
entry can point to a row of a different attempt.

Give DELETE only on the target table named in the applicable section.
Never delete only the live join proof or the opening. Never use TRUNCATE.
If PUBLIC has no default access, give the login CONNECT and give the role
USAGE on `public`. The role must not own the tables. The cascade for a
collection deletion uses the table owner's triggers and needs no additional
DELETE grants.

## Incorrect opened period

Use this command for an invalid opened period with a readable payload.
Pass `base_cycle`, `attempt`, `period_index` and the digest of the period.
Give SELECT on `prt_opened_child_period`, UPDATE on
`prt_opened_child_period.period_index`, and DELETE on `prt_opened_child_period`.

```sql
\set ON_ERROR_STOP on
\if :{?backup_file}
\setenv PRT_DISPUTE_BACKUP_FILE :backup_file
\else
\setenv PRT_DISPUTE_BACKUP_FILE ''
\endif
\set backup_path_state `case "$PRT_DISPUTE_BACKUP_FILE" in /*) if test -d "${PRT_DISPUTE_BACKUP_FILE%/*}" && test ! -e "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then printf new; fi ;; esac`
SELECT true AS backup_path_ok WHERE :'backup_path_state' = 'new'
\gset
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '2min';
SET LOCAL idle_in_transaction_session_timeout = '2min';
SET LOCAL bytea_output = 'hex';
SET LOCAL TimeZone = 'UTC';
SET LOCAL ROLE :"operator_role";
SELECT true AS locked_epoch FROM public.epoch e
JOIN public.application app ON app.id = e.application_id
WHERE e.application_id = :'app_id'::int4 AND e.index = :'epoch_index'::public.uint64
  AND '0x' || pg_catalog.encode(app.iapplication_address, 'hex') = pg_catalog.lower(:'app_address')
  AND e.status NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
FOR SHARE OF e
\gset
SELECT true AS locked_publication FROM public.prt_child_attempt a
JOIN public.prt_child_opening o USING (application_id, epoch_index, base_cycle, attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
FOR KEY SHARE OF a
\gset
SELECT true AS locked_payload FROM public.prt_opened_child_period d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.period_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'period_index'::public.uint64)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256'
FOR UPDATE OF d
\gset
COPY (
  SELECT d.* FROM public.prt_opened_child_period d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.period_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'period_index'::public.uint64)
) TO STDOUT WITH (FORMAT csv, HEADER true)
\g :backup_file
\set saved_copy_rows :ROW_COUNT
\set file_lines `if test -f "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then wc -l < "$PRT_DISPUTE_BACKUP_FILE"; else printf 0; fi`
SELECT true AS backup_ok
WHERE :'saved_copy_rows'::bigint = 1
  AND :'file_lines'::bigint = 1 + 1
\gset
DELETE FROM public.prt_opened_child_period d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.period_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'period_index'::public.uint64)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256'
RETURNING true AS removed
\gset
COMMIT;
\echo Committed exact guarded deletion.
\setenv PRT_DISPUTE_BACKUP_FILE
```

## Incorrect published chunk

Use this command for an invalid published chunk with a readable payload.
Pass `base_cycle`, `attempt`, `chunk_index` and the digest of the chunk.
Give SELECT on `prt_child_period_chunk`, UPDATE on
`prt_child_period_chunk.chunk_index`, and DELETE on `prt_child_period_chunk`.

An active writer can hold the lock on the attempt. A lock wait of 2 s ends
with SQLSTATE `55P03`. Wait for the writer to finish. Run the entire command
again from a new private directory with the current ERROR.

```sql
\set ON_ERROR_STOP on
\if :{?backup_file}
\setenv PRT_DISPUTE_BACKUP_FILE :backup_file
\else
\setenv PRT_DISPUTE_BACKUP_FILE ''
\endif
\set backup_path_state `case "$PRT_DISPUTE_BACKUP_FILE" in /*) if test -d "${PRT_DISPUTE_BACKUP_FILE%/*}" && test ! -e "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then printf new; fi ;; esac`
SELECT true AS backup_path_ok WHERE :'backup_path_state' = 'new'
\gset
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '2min';
SET LOCAL idle_in_transaction_session_timeout = '2min';
SET LOCAL bytea_output = 'hex';
SET LOCAL TimeZone = 'UTC';
SET LOCAL ROLE :"operator_role";
SELECT true AS locked_epoch FROM public.epoch e
JOIN public.application app ON app.id = e.application_id
WHERE e.application_id = :'app_id'::int4 AND e.index = :'epoch_index'::public.uint64
  AND '0x' || pg_catalog.encode(app.iapplication_address, 'hex') = pg_catalog.lower(:'app_address')
  AND e.status NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
FOR SHARE OF e
\gset
SELECT true AS locked_publication FROM public.prt_child_attempt a
JOIN public.prt_child_opening o USING (application_id, epoch_index, base_cycle, attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
FOR KEY SHARE OF a
\gset
SELECT true AS locked_payload FROM public.prt_child_period_chunk d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.attempt, d.chunk_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4, :'chunk_index'::int4)
  AND pg_catalog.encode(pg_catalog.sha256(d.periods || d.span_root::bytea || d.end_state_hash::bytea || pg_catalog.uuid_send(d.session)), 'hex') = :'observed_sha256'
FOR UPDATE OF d
\gset
COPY (
  SELECT d.* FROM public.prt_child_period_chunk d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.attempt, d.chunk_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4, :'chunk_index'::int4)
) TO STDOUT WITH (FORMAT csv, HEADER true)
\g :backup_file
\set saved_copy_rows :ROW_COUNT
\set file_lines `if test -f "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then wc -l < "$PRT_DISPUTE_BACKUP_FILE"; else printf 0; fi`
SELECT true AS backup_ok
WHERE :'saved_copy_rows'::bigint = 1
  AND :'file_lines'::bigint = 1 + 1
\gset
DELETE FROM public.prt_child_period_chunk d
  WHERE (d.application_id, d.epoch_index, d.base_cycle, d.attempt, d.chunk_index) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4, :'chunk_index'::int4)
  AND pg_catalog.encode(pg_catalog.sha256(d.periods || d.span_root::bytea || d.end_state_hash::bytea || pg_catalog.uuid_send(d.session)), 'hex') = :'observed_sha256'
RETURNING true AS removed
\gset
COMMIT;
\echo Committed exact guarded deletion.
\setenv PRT_DISPUTE_BACKUP_FILE
```

## Remove a collection

Both collection commands delete an entire attempt. Stop all node services
that use the database before you run either command. Use the supervisor.
Verify that the node and its machine sessions have exited. Keep the services
stopped until the command finishes. Stopping the services prevents a new period
after COPY. Otherwise cascade removes that period without a CSV record.

Before deletion, check the join and other obligations for this attempt in the
configured block policy view. If that view is inconclusive, keep the collection
and restore the chain read. Restart the node after the deletion completes.

Give SELECT on `prt_child_period_chunk`, `prt_child_session`, and
`prt_child_join_proof`. Give TEMP on the database and DELETE on
`prt_child_attempt`. Each command saves the attempt, opening, proof if
present, chunks and sessions. The cascade also removes the derived opened
periods.

The inventory digest includes the session that opens the final period for
the final-period proof. When the node publishes a collection again, the new
session has a different UUID. Both collection commands reject an old
inventory digest, even when the new collection has the same attempt number
and proof.

## Incorrect siblings before join

Use this command for an invalid proof when the join still needs the proof.
Pass `base_cycle` and `attempt`. Pass both `observed_sha256` for the proof and
`observed_collection_sha256` for the inventory from the same ERROR. Give UPDATE
on `prt_child_join_proof.base_cycle` for the lock on the proof.

```sql
\set ON_ERROR_STOP on
\if :{?backup_file}
\setenv PRT_DISPUTE_BACKUP_FILE :backup_file
\else
\setenv PRT_DISPUTE_BACKUP_FILE ''
\endif
\set backup_path_state `case "$PRT_DISPUTE_BACKUP_FILE" in /*) if test -d "${PRT_DISPUTE_BACKUP_FILE%/*}" && test ! -e "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then printf new; fi ;; esac`
SELECT true AS backup_path_ok WHERE :'backup_path_state' = 'new'
\gset
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '2min';
SET LOCAL idle_in_transaction_session_timeout = '2min';
SET LOCAL bytea_output = 'hex';
SET LOCAL TimeZone = 'UTC';
SET LOCAL ROLE :"operator_role";
SELECT true AS locked_epoch FROM public.epoch e
JOIN public.application app ON app.id = e.application_id
WHERE e.application_id = :'app_id'::int4 AND e.index = :'epoch_index'::public.uint64
  AND '0x' || pg_catalog.encode(app.iapplication_address, 'hex') = pg_catalog.lower(:'app_address')
  AND e.status NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
FOR SHARE OF e
\gset
SELECT true AS locked_publication FROM public.prt_child_attempt a
JOIN public.prt_child_opening o USING (application_id, epoch_index, base_cycle, attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
FOR UPDATE OF a
\gset
SELECT true AS matching_proof FROM public.prt_child_join_proof d
WHERE (d.application_id, d.epoch_index, d.base_cycle) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256'
FOR UPDATE OF d
\gset
CREATE TEMP VIEW dispute_collection_now AS
WITH k AS (
  SELECT :'app_id'::int4 AS application_id, :'epoch_index'::public.uint64 AS epoch_index,
         :'base_cycle'::public.uint256 AS base_cycle, :'attempt'::int4 AS attempt
)
SELECT 1 AS kind_order, 0 AS chunk_order, NULL::uuid AS session_order, 'attempt'::text AS kind, pg_catalog.to_jsonb(a) AS data
FROM public.prt_child_attempt a JOIN k USING (application_id,epoch_index,base_cycle,attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
UNION ALL
SELECT 2, 0, NULL::uuid, 'opening', pg_catalog.to_jsonb(o)
FROM public.prt_child_opening o JOIN k USING (application_id,epoch_index,base_cycle,attempt)
UNION ALL
SELECT 3, 0, NULL::uuid, 'proof', pg_catalog.to_jsonb(p)
FROM public.prt_child_join_proof p JOIN k USING (application_id,epoch_index,base_cycle)
UNION ALL
SELECT 4, c.chunk_index, NULL::uuid, 'chunk', pg_catalog.to_jsonb(c)
FROM public.prt_child_period_chunk c JOIN k USING (application_id,epoch_index,base_cycle,attempt)
UNION ALL
SELECT 5, 0, s.session, 'session', pg_catalog.to_jsonb(s)
FROM public.prt_child_session s JOIN k USING (application_id,epoch_index,base_cycle,attempt);
CREATE TEMP TABLE dispute_collection_copy ON COMMIT DROP AS
SELECT * FROM pg_temp.dispute_collection_now;
SELECT true AS matching_observation, pg_catalog.count(*) AS expected_copy_rows
FROM pg_temp.dispute_collection_copy
HAVING pg_catalog.count(*) > 0 AND :'observed_collection_sha256' = pg_catalog.encode(pg_catalog.sha256(
    pg_catalog.string_agg(
      pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.jsonb_build_array(kind,data)::text,'UTF8')),
      ''::bytea ORDER BY kind_order,chunk_order,session_order)
  ), 'hex')
\gset
COPY (
  SELECT kind,data FROM pg_temp.dispute_collection_copy ORDER BY kind_order,chunk_order,session_order
) TO STDOUT WITH (FORMAT csv, HEADER true)
\g :backup_file
\set saved_copy_rows :ROW_COUNT
\set file_lines `if test -f "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then wc -l < "$PRT_DISPUTE_BACKUP_FILE"; else printf 0; fi`
SELECT true AS backup_ok
WHERE :'saved_copy_rows'::bigint = :'expected_copy_rows'::bigint
  AND :'file_lines'::bigint = :'expected_copy_rows'::bigint + 1
\gset
DELETE FROM public.prt_child_attempt a
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND :'observed_collection_sha256' = (
    SELECT pg_catalog.encode(pg_catalog.sha256(
    pg_catalog.string_agg(
      pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.jsonb_build_array(kind,data)::text,'UTF8')),
      ''::bytea ORDER BY kind_order,chunk_order,session_order)
  ), 'hex') FROM pg_temp.dispute_collection_now
  )
  AND EXISTS (SELECT 1 FROM public.prt_child_join_proof d
WHERE (d.application_id, d.epoch_index, d.base_cycle) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256)
  AND pg_catalog.encode(pg_catalog.sha256(d.payload), 'hex') = :'observed_sha256')
RETURNING true AS removed
\gset
DROP VIEW pg_temp.dispute_collection_now;
COMMIT;
\echo Committed exact guarded attempt deletion.
\setenv PRT_DISPUTE_BACKUP_FILE
```

## Invalid opening, invalid collection root, or missing proof

Use this command for an invalid opening, a collection that fails its root
check, or a missing proof. Pass `base_cycle`, `attempt`, and the inventory
digest in `observed_sha256`. If the node's root is already on chain, a new
collection must reproduce that same root, because the node does not join
again with a different root. The command deletes the attempt with its
opening and proof together.

```sql
\set ON_ERROR_STOP on
\if :{?backup_file}
\setenv PRT_DISPUTE_BACKUP_FILE :backup_file
\else
\setenv PRT_DISPUTE_BACKUP_FILE ''
\endif
\set backup_path_state `case "$PRT_DISPUTE_BACKUP_FILE" in /*) if test -d "${PRT_DISPUTE_BACKUP_FILE%/*}" && test ! -e "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then printf new; fi ;; esac`
SELECT true AS backup_path_ok WHERE :'backup_path_state' = 'new'
\gset
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '2min';
SET LOCAL idle_in_transaction_session_timeout = '2min';
SET LOCAL bytea_output = 'hex';
SET LOCAL TimeZone = 'UTC';
SET LOCAL ROLE :"operator_role";
SELECT true AS locked_epoch FROM public.epoch e
JOIN public.application app ON app.id = e.application_id
WHERE e.application_id = :'app_id'::int4 AND e.index = :'epoch_index'::public.uint64
  AND '0x' || pg_catalog.encode(app.iapplication_address, 'hex') = pg_catalog.lower(:'app_address')
  AND e.status NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
FOR SHARE OF e
\gset
SELECT true AS locked_publication FROM public.prt_child_attempt a
JOIN public.prt_child_opening o USING (application_id, epoch_index, base_cycle, attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
FOR UPDATE OF a
\gset
CREATE TEMP VIEW dispute_collection_now AS
WITH k AS (
  SELECT :'app_id'::int4 AS application_id, :'epoch_index'::public.uint64 AS epoch_index,
         :'base_cycle'::public.uint256 AS base_cycle, :'attempt'::int4 AS attempt
)
SELECT 1 AS kind_order, 0 AS chunk_order, NULL::uuid AS session_order, 'attempt'::text AS kind, pg_catalog.to_jsonb(a) AS data
FROM public.prt_child_attempt a JOIN k USING (application_id,epoch_index,base_cycle,attempt)
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
UNION ALL
SELECT 2, 0, NULL::uuid, 'opening', pg_catalog.to_jsonb(o)
FROM public.prt_child_opening o JOIN k USING (application_id,epoch_index,base_cycle,attempt)
UNION ALL
SELECT 3, 0, NULL::uuid, 'proof', pg_catalog.to_jsonb(p)
FROM public.prt_child_join_proof p JOIN k USING (application_id,epoch_index,base_cycle)
UNION ALL
SELECT 4, c.chunk_index, NULL::uuid, 'chunk', pg_catalog.to_jsonb(c)
FROM public.prt_child_period_chunk c JOIN k USING (application_id,epoch_index,base_cycle,attempt)
UNION ALL
SELECT 5, 0, s.session, 'session', pg_catalog.to_jsonb(s)
FROM public.prt_child_session s JOIN k USING (application_id,epoch_index,base_cycle,attempt);
CREATE TEMP TABLE dispute_collection_copy ON COMMIT DROP AS
SELECT * FROM pg_temp.dispute_collection_now;
SELECT true AS matching_observation, pg_catalog.count(*) AS expected_copy_rows
FROM pg_temp.dispute_collection_copy
HAVING pg_catalog.count(*) > 0 AND :'observed_sha256' = pg_catalog.encode(pg_catalog.sha256(
    pg_catalog.string_agg(
      pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.jsonb_build_array(kind,data)::text,'UTF8')),
      ''::bytea ORDER BY kind_order,chunk_order,session_order)
  ), 'hex')
\gset
COPY (
  SELECT kind,data FROM pg_temp.dispute_collection_copy ORDER BY kind_order,chunk_order,session_order
) TO STDOUT WITH (FORMAT csv, HEADER true)
\g :backup_file
\set saved_copy_rows :ROW_COUNT
\set file_lines `if test -f "$PRT_DISPUTE_BACKUP_FILE" && test ! -L "$PRT_DISPUTE_BACKUP_FILE"; then wc -l < "$PRT_DISPUTE_BACKUP_FILE"; else printf 0; fi`
SELECT true AS backup_ok
WHERE :'saved_copy_rows'::bigint = :'expected_copy_rows'::bigint
  AND :'file_lines'::bigint = :'expected_copy_rows'::bigint + 1
\gset
DELETE FROM public.prt_child_attempt a
WHERE (a.application_id, a.epoch_index, a.base_cycle, a.attempt) = (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND (a.application_id, a.epoch_index, a.base_cycle, a.attempt) IS NOT DISTINCT FROM (:'app_id'::int4, :'epoch_index'::public.uint64, :'base_cycle'::public.uint256, :'attempt'::int4)
  AND :'observed_sha256' = (
    SELECT pg_catalog.encode(pg_catalog.sha256(
    pg_catalog.string_agg(
      pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.jsonb_build_array(kind,data)::text,'UTF8')),
      ''::bytea ORDER BY kind_order,chunk_order,session_order)
  ), 'hex') FROM pg_temp.dispute_collection_now
  )
RETURNING true AS removed
\gset
DROP VIEW pg_temp.dispute_collection_now;
COMMIT;
\echo Committed exact guarded attempt deletion.
\setenv PRT_DISPUTE_BACKUP_FILE
```
