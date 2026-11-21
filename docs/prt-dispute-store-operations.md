# PRT dispute storage operations

When the node reports `prt_dispute_artifact_invalid`, save the bytes before
you delete a row. Use the application ID, address, epoch, key and lowercase
SHA-256 digest from the current ERROR. The deadline in the ERROR is a block
number. A root entry sample has a 2 KiB payload.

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
  AND e.status::text NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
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
