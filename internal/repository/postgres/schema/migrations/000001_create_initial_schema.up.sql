-- (c) Cartesi and individual authors (see AUTHORS)
-- SPDX-License-Identifier: Apache-2.0 (see LICENSE)

BEGIN;

CREATE DOMAIN "ethereum_address" AS BYTEA CHECK (octet_length(VALUE) = 20);
CREATE DOMAIN "uint64" AS NUMERIC(20, 0) CHECK (VALUE >= 0 AND VALUE <= 18446744073709551615);
CREATE DOMAIN "hash" AS BYTEA CHECK (octet_length(VALUE) = 32);

CREATE TYPE "ApplicationStatus" AS ENUM (
    'OK',
    'FAILED',
    'DIVERGED',
    'CORRUPTED',
    'GUEST_EXCEPTION',
    'MACHINE_HALTED',
    'MCYCLE_OVERFLOW',
    'UNEXPECTED_YIELD');

CREATE TYPE "InputCompletionStatus" AS ENUM (
    'NONE',
    'ACCEPTED',
    'REJECTED',
    'EXCEPTION',
    'MACHINE_HALTED',
    'OVERFLOW',
    'UNEXPECTED_YIELD',
    'NOT_EXECUTED');

CREATE TYPE "DefaultBlock" AS ENUM ('FINALIZED', 'LATEST', 'PENDING', 'SAFE');

CREATE TYPE "EpochStatus" AS ENUM (
    'OPEN',
    'CLOSED',
    'INPUTS_PROCESSED',
    'CLAIM_COMPUTED',
    'CLAIM_SUBMITTED',
    'CLAIM_WON',
    'CLAIM_STAGED',
    'CLAIM_ACCEPTED',
    'CLAIM_LOST',
    'CLAIM_NO_WINNER');


CREATE TYPE "Consensus" AS ENUM ('AUTHORITY', 'QUORUM', 'PRT');

CREATE TYPE "MatchDeletionReason" AS ENUM ('STEP', 'TIMEOUT', 'CHILD_TOURNAMENT', 'NOT_DELETED');

CREATE TYPE "WinnerCommitment" AS ENUM ('NONE', 'ONE', 'TWO');

CREATE FUNCTION "update_updated_at_column"()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION check_hash_siblings(arr BYTEA[])
RETURNS BOOLEAN AS $$
DECLARE
    elem BYTEA;
BEGIN
    IF arr IS NULL THEN
        RETURN TRUE; -- NULL array is allowed
    END IF;

    FOREACH elem IN ARRAY arr
    LOOP
        IF elem IS NULL OR octet_length(elem) <> 32 THEN
            RETURN FALSE; -- any element not 32 bytes => fail
        END IF;
    END LOOP;

    RETURN TRUE;
END;
$$ LANGUAGE plpgsql IMMUTABLE;

CREATE TABLE "application"
(
    "id" INT GENERATED ALWAYS AS IDENTITY,
    "name" VARCHAR(4096) UNIQUE NOT NULL CHECK ("name" ~ '^[a-z0-9_-]+$'),
    -- The CLI reads an argument that starts with 0x or 0X as an application
    -- address, so it cannot name such an application. CHECK constraints run
    -- in name order: this one runs before application_name_check and gives
    -- the reason also for a 0X name.
    CONSTRAINT "application_name_address_prefix_check" CHECK ("name" !~ '^0[xX]'),
    "iapplication_address" ethereum_address UNIQUE NOT NULL,
    "iconsensus_address" ethereum_address NOT NULL,
    "iinputbox_address" ethereum_address NOT NULL,
    "iinputbox_block" uint64 NOT NULL,
    "template_hash" hash NOT NULL,
    "template_uri" VARCHAR(4096) NOT NULL,
    "epoch_length" uint64 NOT NULL,
    -- claim_staging_period is a cache of the on-chain immutable returned by
    -- IConsensus.getClaimStagingPeriod(). On-chain, submitClaim() always
    -- both submits and stages in the same tx (Authority._submitClaim +
    -- _stageClaim, atomic). acceptClaim() is a separate tx that requires
    -- claim.status == STAGED AND block.number - stagingBlockNumber >=
    -- claim_staging_period. With DEFAULT 0, acceptClaim can fire as early
    -- as the block immediately after staging; with N > 0, accept must wait
    -- N blocks past the staging block. A cached value lower than the chain
    -- value causes ClaimStagingPeriodNotOverYet reverts that the claimer
    -- reclassifies as retry-later (see handleAcceptClaimRevert) — one
    -- wasted broadcast per tick until reality catches up; bounded.
    -- The chain is the source of truth; this column is populated once at
    -- register time from getClaimStagingPeriod().
    "claim_staging_period" uint64 NOT NULL DEFAULT 0,
    "withdrawal_guardian" ethereum_address NOT NULL DEFAULT '\x0000000000000000000000000000000000000000',
    "withdrawal_log2_leaves_per_account" SMALLINT NOT NULL DEFAULT 0 CHECK ("withdrawal_log2_leaves_per_account" BETWEEN 0 AND 255),
    "withdrawal_log2_max_num_of_accounts" SMALLINT NOT NULL DEFAULT 0 CHECK ("withdrawal_log2_max_num_of_accounts" BETWEEN 0 AND 255),
    "withdrawal_accounts_drive_start_index" uint64 NOT NULL DEFAULT 0,
    "withdrawal_output_builder" ethereum_address NOT NULL DEFAULT '\x0000000000000000000000000000000000000000',
    "consensus_type" "Consensus" NOT NULL,
    -- Root log2step checked at registration. PRT checks it again against the factory.
    "prt_root_log2_step" SMALLINT,
    CONSTRAINT "application_prt_root_log2_step_check" CHECK (
        ("consensus_type" = 'PRT' AND "prt_root_log2_step" IS NOT NULL AND "prt_root_log2_step" BETWEEN 29 AND 38)
        OR ("consensus_type" <> 'PRT' AND "prt_root_log2_step" IS NULL)
    ),
    "enabled" BOOLEAN NOT NULL DEFAULT true,
    "status" "ApplicationStatus" NOT NULL DEFAULT 'OK',
    "reason" VARCHAR(4096),
    -- Earliest known input execution stop. Final validator root findings
    -- remain on the epoch and do not change this boundary.
    "problem_epoch_index" uint64,
    "problem_kind" "ApplicationStatus",
    "problem_input_index" uint64,
    CONSTRAINT "application_problem_shape" CHECK (
        ("problem_epoch_index" IS NULL AND "problem_kind" IS NULL AND "problem_input_index" IS NULL)
        OR ("problem_epoch_index" IS NOT NULL AND "problem_kind" IS NOT NULL
            AND "problem_input_index" IS NOT NULL
            AND "problem_kind" IN ('GUEST_EXCEPTION', 'MACHINE_HALTED',
                'MCYCLE_OVERFLOW', 'UNEXPECTED_YIELD'))
    ),
    "last_epoch_check_block" uint64 NOT NULL,
    "last_input_check_block" uint64 NOT NULL,
    -- Verification can lag behind the complete stage and accept facts.
    "last_claim_check_block" uint64 NOT NULL DEFAULT 0,
    "last_claim_fact_check_block" uint64 NOT NULL DEFAULT 0,
    "last_output_check_block" uint64 NOT NULL,
    "last_tournament_check_block" uint64 NOT NULL,
    "last_foreclose_check_block" uint64 NOT NULL DEFAULT 0,
    "last_accounts_drive_proved_check_block" uint64 NOT NULL DEFAULT 0,
    "last_withdrawal_check_block" uint64 NOT NULL DEFAULT 0,
    "processed_inputs" uint64 NOT NULL,
    -- foreclose_block / accounts_drive_proved_block use 0 as the "not yet
    -- observed" sentinel — block 0 is structurally unreachable for the
    -- corresponding events. The companion hash columns are nullable: a Hash
    -- has no natural unreachable value, so NULL is the canonical "not set"
    -- indicator rather than a manufactured zero-hash literal.
    "foreclose_block" uint64 NOT NULL DEFAULT 0,
    "foreclose_transaction" hash,
    "accounts_drive_proved_block" uint64 NOT NULL DEFAULT 0,
    "accounts_drive_proved_transaction" hash,
    "accounts_drive_merkle_root" hash,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "reason_required_for_failure_statuses" CHECK (NOT (
        "status" IN (
            'FAILED',
            'DIVERGED',
            'CORRUPTED',
            'GUEST_EXCEPTION',
            'MACHINE_HALTED',
            'MCYCLE_OVERFLOW',
            'UNEXPECTED_YIELD')
        AND ("reason" IS NULL OR LENGTH("reason") = 0))),
    -- The foreclose pair is populated together by the atomic foreclosure
    -- marker+cursor repository write (set-once, first-writer-wins via WHERE
    -- foreclose_block = 0). This CHECK enforces the same invariant at the
    -- schema level: either both unset (block = 0, tx IS NULL) or both set
    -- together. A future code path that wrote one without the other is
    -- rejected at the DB boundary.
    CONSTRAINT "foreclose_block_and_tx_set_together"
        CHECK (("foreclose_block" = 0) = ("foreclose_transaction" IS NULL)),
    -- Same invariant for the drive-proved pair (set together by the atomic
    -- drive-proved marker+cursor repository write); the merkle root is
    -- recorded only when a proved-block is observed, so all three
    -- drive-proved columns are co-set.
    CONSTRAINT "accounts_drive_proved_columns_set_together"
        CHECK (("accounts_drive_proved_block" = 0)
               = ("accounts_drive_proved_transaction" IS NULL)
               AND ("accounts_drive_proved_block" = 0)
               = ("accounts_drive_merkle_root" IS NULL)),
    CONSTRAINT "application_pkey" PRIMARY KEY ("id")
);

-- Supports ListApplications(ForeclosureRecorded = true), used by the claimer's
-- listEnabledForeclosedNonPRTApps once per tick. The filtered set is small
-- (foreclosed apps), so a partial index keyed on foreclose_block > 0 keeps
-- the scan an index-only seek even as the application table grows.
CREATE INDEX "application_foreclosed_idx" ON "application"("id")
    WHERE "foreclose_block" > 0;

CREATE TRIGGER "application_set_updated_at" BEFORE UPDATE ON "application"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

-- A registration keeps its consensus type and its PRT root log2step.
CREATE FUNCTION enforce_application_registration_immutability() RETURNS trigger AS $$
BEGIN
    IF NEW.consensus_type IS DISTINCT FROM OLD.consensus_type THEN
        RAISE EXCEPTION 'application consensus type is fixed after deployment'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'application_consensus_immutable';
    END IF;
    IF NEW.prt_root_log2_step IS DISTINCT FROM OLD.prt_root_log2_step THEN
        RAISE EXCEPTION 'application PRT root log2step is fixed after registration'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'application_prt_root_log2_step_immutable';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "application_registration_immutability_check"
    BEFORE UPDATE OF "consensus_type", "prt_root_log2_step" ON "application"
    FOR EACH ROW WHEN (NEW."consensus_type" IS DISTINCT FROM OLD."consensus_type"
        OR NEW."prt_root_log2_step" IS DISTINCT FROM OLD."prt_root_log2_step")
    EXECUTE FUNCTION enforce_application_registration_immutability();

CREATE OR REPLACE FUNCTION validate_application_status_transition()
RETURNS TRIGGER AS $$
BEGIN
    -- Execution terminals are outcomes of a run from a healthy machine. They
    -- cannot be entered from FAILED or another terminal status by an unrelated
    -- status writer.
    IF NEW.status IN (
        'GUEST_EXCEPTION'::"ApplicationStatus",
        'MACHINE_HALTED'::"ApplicationStatus",
        'MCYCLE_OVERFLOW'::"ApplicationStatus",
        'UNEXPECTED_YIELD'::"ApplicationStatus")
       AND NEW.status <> OLD.status
       AND OLD.status <> 'OK'::"ApplicationStatus"
    THEN
        RAISE EXCEPTION 'cannot enter execution-terminal status % from application status %', NEW.status, OLD.status;
    END IF;

    -- The first integrity failure is final. Execution stops can escalate
    -- to a genuine integrity finding while retaining their typed epoch boundary.
    IF OLD.status IN ('DIVERGED'::"ApplicationStatus", 'CORRUPTED'::"ApplicationStatus")
       AND (NEW.status <> OLD.status OR NEW.reason IS DISTINCT FROM OLD.reason)
    THEN
        RAISE EXCEPTION 'cannot change status or reason of a terminal (%) application', OLD.status;
    END IF;

    IF OLD.status IN (
        'GUEST_EXCEPTION'::"ApplicationStatus", 'MACHINE_HALTED'::"ApplicationStatus",
        'MCYCLE_OVERFLOW'::"ApplicationStatus", 'UNEXPECTED_YIELD'::"ApplicationStatus")
       AND NOT (
           NEW.status IN ('DIVERGED'::"ApplicationStatus", 'CORRUPTED'::"ApplicationStatus")
           OR (NEW.status = OLD.status AND NEW.reason IS NOT DISTINCT FROM OLD.reason)
       )
    THEN
        RAISE EXCEPTION 'cannot change status or reason of a terminal (%) application', OLD.status;
    END IF;

    -- Foreclosure is one-way and lives in foreclose_block, not in status: a
    -- status write must never clear the foreclosure marker.
    IF OLD.foreclose_block <> 0 AND NEW.foreclose_block = 0 THEN
        RAISE EXCEPTION 'cannot clear foreclose_block of a foreclosed application';
    END IF;

    -- Clear a stale failure reason when health returns to OK.
    IF NEW.status = 'OK'::"ApplicationStatus" THEN
        NEW.reason := NULL;
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "application_validate_status_transition" BEFORE UPDATE ON "application"
FOR EACH ROW EXECUTE FUNCTION validate_application_status_transition();

CREATE TYPE "VerificationKind" AS ENUM ('REGISTRATION', 'DISPUTE_DEPLOYMENT');
CREATE TYPE "VerificationResult" AS ENUM ('VERIFIED', 'MISMATCH');

CREATE TABLE "application_verification" (
    "application_id" INT NOT NULL,
    "kind" "VerificationKind" NOT NULL,
    "result" "VerificationResult" NOT NULL,
    "cause" TEXT,
    "block_number" uint64 NOT NULL,
    "node_version" TEXT NOT NULL,
    "checked_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "application_verification_pkey" PRIMARY KEY ("application_id", "kind"),
    CONSTRAINT "application_verification_application_fkey"
        FOREIGN KEY ("application_id") REFERENCES "application"("id") ON DELETE CASCADE,
    CONSTRAINT "application_verification_cause_check"
        CHECK (("result" = 'VERIFIED' AND "cause" IS NULL)
            OR ("result" = 'MISMATCH' AND "cause" IS NOT NULL AND btrim("cause") <> ''))
);

CREATE TABLE "execution_parameters" (
    "application_id" INT PRIMARY KEY,
    "snapshot_gap_inputs" uint64 NOT NULL DEFAULT 0,
    "advance_inc_cycles" BIGINT NOT NULL CHECK ("advance_inc_cycles" > 0) DEFAULT 4194304, -- 1 << 22
    "advance_max_cycles" BIGINT NOT NULL CHECK ("advance_max_cycles" >= 0 AND "advance_max_cycles" <= 281474976710655) DEFAULT 0, -- 0 uses the machine's fixed (1 << 48) - 1 cycle span
    "inspect_inc_cycles" BIGINT NOT NULL CHECK ("inspect_inc_cycles" > 0) DEFAULT 4194304, -- 1 << 22
    "inspect_max_cycles" BIGINT NOT NULL CHECK ("inspect_max_cycles" >= 0 AND "inspect_max_cycles" <= 281474976710655) DEFAULT 0, -- 0 uses the machine's fixed (1 << 48) - 1 cycle span
    "advance_inc_deadline" BIGINT NOT NULL CHECK ("advance_inc_deadline" > 0) DEFAULT 10000000000, -- 10s
    "advance_max_deadline" BIGINT NOT NULL CHECK ("advance_max_deadline" >= 0) DEFAULT 0, -- 0 disables the cumulative limit
    "inspect_inc_deadline" BIGINT NOT NULL CHECK ("inspect_inc_deadline" > 0) DEFAULT 10000000000, --10s
    "inspect_max_deadline" BIGINT NOT NULL CHECK ("inspect_max_deadline" > 0) DEFAULT 180000000000, -- 180s
    "load_deadline" BIGINT NOT NULL CHECK ("load_deadline" > 0) DEFAULT 300000000000, -- 300s
    "store_deadline" BIGINT NOT NULL CHECK ("store_deadline" > 0) DEFAULT 180000000000, -- 180s
    "fast_deadline" BIGINT NOT NULL CHECK ("fast_deadline" > 0) DEFAULT 5000000000, -- 5s
    "max_concurrent_inspects" INT NOT NULL CHECK ("max_concurrent_inspects" > 0) DEFAULT 10,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "execution_parameters_application_id_fkey" FOREIGN KEY ("application_id") REFERENCES "application"("id") ON DELETE CASCADE
);

CREATE FUNCTION check_snapshot_gap_inputs()
RETURNS TRIGGER AS $$
BEGIN
    IF NEW.snapshot_gap_inputs = 0 AND EXISTS (
        SELECT FROM application WHERE id = NEW.application_id AND consensus_type = 'PRT'
    ) THEN
        RAISE EXCEPTION 'snapshot_gap_inputs must be at least 1 for a PRT application'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "execution_parameters_check_snapshot_gap"
    BEFORE INSERT OR UPDATE OF "snapshot_gap_inputs" ON "execution_parameters"
    FOR EACH ROW EXECUTE FUNCTION check_snapshot_gap_inputs();

CREATE TRIGGER "execution_parameters_set_updated_at" BEFORE UPDATE ON "execution_parameters"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "epoch"
(
    "application_id" int4 NOT NULL,
    "index" uint64 NOT NULL,
    "first_block" uint64 NOT NULL,
    "last_block" uint64 NOT NULL,
    "input_index_lower_bound" uint64 NOT NULL,
    "input_index_upper_bound" uint64 NOT NULL,
    "snapshot_gap_inputs" uint64,
    "machine_hash" hash,
    "tx_buffer_data_block" hash,
    "calculated_outputs_root" hash,
    "tx_buffer_proof" BYTEA[],
    "iflags_y_data_block" hash,
    "iflags_y_proof" BYTEA[],
    "htif_tohost_data_block" hash,
    "htif_tohost_proof" BYTEA[],
    "commitment" hash,
    "commitment_proof" BYTEA[],
    "tournament_address" ethereum_address,
    "status" "EpochStatus" NOT NULL,
    "foreclosed" BOOLEAN NOT NULL DEFAULT false,
    "submitted_at_block" uint64,
    "submitted_transaction_hash" hash,
    "chain_machine_hash" hash,
    "chain_outputs_root" hash,
    "staged_at_block" uint64,
    "staged_transaction_hash" hash,
    "accepted_at_block" uint64,
    "accepted_transaction_hash" hash,
    "virtual_index" uint64 NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "epoch_pkey" PRIMARY KEY ("application_id", "index"),
    CONSTRAINT "epoch_application_id_virtual_index_unique" UNIQUE ("application_id", "virtual_index"),
    CONSTRAINT "epoch_application_id_fkey" FOREIGN KEY ("application_id") REFERENCES "application"("id") ON DELETE CASCADE,
    CONSTRAINT "epoch_block_bounds_check" CHECK ("first_block" <= "last_block"),
    CONSTRAINT "epoch_input_bounds_check" CHECK ("input_index_lower_bound" <= "input_index_upper_bound"),
    -- Local computation keeps its root through settlement and foreclosure.
    CONSTRAINT "epoch_calculated_outputs_root_check" CHECK (
        ("calculated_outputs_root" IS NULL) = ("status" IN ('OPEN', 'CLOSED', 'INPUTS_PROCESSED'))
    ),
    CONSTRAINT "epoch_tx_buffer_proof_elements_check" CHECK (check_hash_siblings("tx_buffer_proof")),
    CONSTRAINT "epoch_iflags_y_proof_elements_check" CHECK (check_hash_siblings("iflags_y_proof")),
    CONSTRAINT "epoch_htif_tohost_proof_elements_check" CHECK (check_hash_siblings("htif_tohost_proof")),
    -- A proof is either absent or complete, even while the epoch is CLOSED.
    -- This prevents a crash or ad-hoc write from leaving a mixed tuple that a
    -- later reader could mistake for a usable terminal-state commitment.
    CONSTRAINT "epoch_state_proof_tuple_check" CHECK (
        (
            "machine_hash" IS NULL
            AND "tx_buffer_data_block" IS NULL
            AND "tx_buffer_proof" IS NULL
            AND "iflags_y_data_block" IS NULL
            AND "iflags_y_proof" IS NULL
            AND "htif_tohost_data_block" IS NULL
            AND "htif_tohost_proof" IS NULL
        )
        OR (
            "machine_hash" IS NOT NULL
            AND "tx_buffer_data_block" IS NOT NULL
            AND "tx_buffer_proof" IS NOT NULL
            AND cardinality("tx_buffer_proof") = 59
            AND "iflags_y_data_block" IS NOT NULL
            AND "iflags_y_proof" IS NOT NULL
            AND cardinality("iflags_y_proof") = 59
            AND "htif_tohost_data_block" IS NOT NULL
            AND "htif_tohost_proof" IS NOT NULL
            AND cardinality("htif_tohost_proof") = 59
        )
    ),
    -- Every published epoch carries the complete machine proof.
    CONSTRAINT "epoch_published_validity_proof_check" CHECK (
        "status" IN ('OPEN', 'CLOSED')
        OR (
            "machine_hash" IS NOT NULL
            AND "tx_buffer_data_block" IS NOT NULL
            AND "tx_buffer_proof" IS NOT NULL
            AND cardinality("tx_buffer_proof") = 59
            AND "iflags_y_data_block" IS NOT NULL
            AND "iflags_y_proof" IS NOT NULL
            AND cardinality("iflags_y_proof") = 59
            AND "htif_tohost_data_block" IS NOT NULL
            AND "htif_tohost_proof" IS NOT NULL
            AND cardinality("htif_tohost_proof") = 59
        )
    ),
    CONSTRAINT "epoch_submission_pair_check" CHECK (
        ("submitted_at_block" IS NULL) = ("submitted_transaction_hash" IS NULL)
    ),
    CONSTRAINT "epoch_stage_pair_check" CHECK (
        ("staged_at_block" IS NULL) = ("staged_transaction_hash" IS NULL)
    ),
    CONSTRAINT "epoch_accept_pair_check" CHECK (
        ("accepted_at_block" IS NULL) = ("accepted_transaction_hash" IS NULL)
    ),
    CONSTRAINT "epoch_foreclosed_accept_check" CHECK (NOT "foreclosed" OR "accepted_at_block" IS NULL),
    CONSTRAINT "epoch_matching_submission_check" CHECK (
        "status" <> 'CLAIM_SUBMITTED' OR "submitted_at_block" IS NOT NULL
    ),
    CONSTRAINT "epoch_staged_requires_block" CHECK ("status" <> 'CLAIM_STAGED' OR "staged_at_block" IS NOT NULL),
    CONSTRAINT "epoch_accepted_requires_block" CHECK ("status" <> 'CLAIM_ACCEPTED' OR "accepted_at_block" IS NOT NULL),
    CONSTRAINT "epoch_matching_result_check" CHECK (
        "status" NOT IN ('CLAIM_STAGED', 'CLAIM_ACCEPTED')
        OR ("chain_machine_hash" IS NOT NULL AND "machine_hash" IS NOT NULL AND "chain_machine_hash" = "machine_hash"
            AND "chain_outputs_root" IS NOT NULL AND "tx_buffer_data_block" IS NOT NULL
            AND "chain_outputs_root" = "tx_buffer_data_block")
    ),
    CONSTRAINT "epoch_won_result_check" CHECK (
        "status" <> 'CLAIM_WON'
        OR ("chain_machine_hash" IS NOT NULL AND "machine_hash" IS NOT NULL AND "chain_machine_hash" = "machine_hash")
    ),
    CONSTRAINT "epoch_no_winner_evidence_check" CHECK (
        "status" <> 'CLAIM_NO_WINNER'
        OR ("calculated_outputs_root" IS NOT NULL AND "chain_machine_hash" IS NULL AND "chain_outputs_root" IS NULL
            AND "staged_at_block" IS NULL AND "accepted_at_block" IS NULL)
    ),
    CONSTRAINT "epoch_lost_result_check" CHECK (
        "status" <> 'CLAIM_LOST'
        OR ("chain_machine_hash" IS NOT NULL AND "machine_hash" IS NOT NULL AND "chain_machine_hash" <> "machine_hash")
        OR ("chain_outputs_root" IS NOT NULL AND "tx_buffer_data_block" IS NOT NULL
            AND "chain_outputs_root" <> "tx_buffer_data_block")
    )
);

CREATE INDEX "epoch_last_block_idx" ON "epoch"("application_id", "last_block");
CREATE INDEX "epoch_status_idx" ON "epoch"("application_id", "status");
CREATE INDEX "epoch_accepted_snapshot_idx" ON "epoch"("application_id", "index")
    WHERE "status" = 'CLAIM_ACCEPTED';
CREATE INDEX "epoch_accepted_without_submission_idx" ON "epoch"("application_id", "index")
    WHERE "status" = 'CLAIM_ACCEPTED' AND "submitted_at_block" IS NULL;
CREATE INDEX "epoch_unvalidated_idx" ON "epoch"("application_id", "first_block")
    WHERE "calculated_outputs_root" IS NULL;
CREATE INDEX "epoch_unpublished_idx" ON "epoch"("application_id", "first_block")
    WHERE "status" IN ('OPEN','CLOSED');
CREATE INDEX "epoch_unreconciled_idx" ON "epoch"("application_id", "first_block")
    WHERE NOT "foreclosed" AND "accepted_at_block" IS NULL;
CREATE INDEX "epoch_claim_diagnostics_idx" ON "epoch"("application_id", "index")
  WHERE NOT (substring("htif_tohost_data_block", 17, 4) = '\x20000000'::bytea
             AND "calculated_outputs_root" = "tx_buffer_data_block")
        OR ("staged_at_block" IS NOT NULL AND "accepted_at_block" IS NULL);
CREATE INDEX "epoch_publishable_candidates_idx" ON "epoch"("application_id", "index")
    WHERE "calculated_outputs_root" IS NOT NULL AND "accepted_at_block" IS NULL
      AND NOT "foreclosed" AND "status" <> 'CLAIM_LOST';

CREATE TRIGGER "epoch_set_updated_at" BEFORE UPDATE ON "epoch"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE FUNCTION enforce_epoch_status_transition() RETURNS trigger AS $$
DECLARE
    app_consensus "Consensus";
    observation_policy text;
BEGIN
    IF OLD.foreclosed AND NOT NEW.foreclosed THEN
        RAISE EXCEPTION 'cannot clear epoch foreclosure';
    END IF;
    IF OLD.calculated_outputs_root IS NOT NULL
       AND NEW.calculated_outputs_root IS DISTINCT FROM OLD.calculated_outputs_root THEN
        RAISE EXCEPTION 'calculated outputs root cannot change after local computation';
    END IF;
    IF OLD.calculated_outputs_root IS NOT NULL
       AND ROW(NEW.commitment, NEW.commitment_proof) IS DISTINCT FROM ROW(OLD.commitment, OLD.commitment_proof) THEN
        RAISE EXCEPTION 'cannot replace the published epoch commitment or its proof'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'epoch_evidence_immutable';
    END IF;
    IF (OLD.submitted_at_block IS NOT NULL
          AND ROW(NEW.submitted_at_block, NEW.submitted_transaction_hash)
              IS DISTINCT FROM ROW(OLD.submitted_at_block, OLD.submitted_transaction_hash))
       OR (OLD.accepted_at_block IS NOT NULL
          AND ROW(NEW.accepted_at_block, NEW.accepted_transaction_hash)
              IS DISTINCT FROM ROW(OLD.accepted_at_block, OLD.accepted_transaction_hash))
       OR (OLD.chain_machine_hash IS NOT NULL AND NEW.chain_machine_hash IS DISTINCT FROM OLD.chain_machine_hash)
       OR (OLD.chain_outputs_root IS NOT NULL AND NEW.chain_outputs_root IS DISTINCT FROM OLD.chain_outputs_root) THEN
        RAISE EXCEPTION 'cannot replace observed epoch evidence'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'epoch_evidence_immutable';
    END IF;
    IF OLD.staged_at_block IS NOT NULL
       AND ROW(NEW.staged_at_block, NEW.staged_transaction_hash)
           IS DISTINCT FROM ROW(OLD.staged_at_block, OLD.staged_transaction_hash) THEN
        SELECT value->>'DefaultBlock' INTO observation_policy FROM node_config
        WHERE key = CASE
            WHEN EXISTS (SELECT FROM application WHERE id = NEW.application_id AND consensus_type = 'PRT') THEN 'evm-reader'
            ELSE 'claimer'
        END;
        IF (observation_policy IN ('SAFE', 'LATEST')
            AND NEW.staged_at_block IS NOT NULL
            AND OLD.accepted_at_block IS NULL AND NEW.accepted_at_block IS NULL
            AND (EXISTS (SELECT FROM application WHERE id = NEW.application_id AND consensus_type = 'PRT')
                OR (OLD.chain_machine_hash IS NOT NULL AND OLD.chain_outputs_root IS NOT NULL))
            AND NEW.chain_machine_hash IS NOT DISTINCT FROM OLD.chain_machine_hash
            AND NEW.chain_outputs_root IS NOT DISTINCT FROM OLD.chain_outputs_root) IS NOT TRUE THEN
            RAISE EXCEPTION 'cannot replace observed epoch stage'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'epoch_evidence_immutable';
        END IF;
    END IF;
    IF OLD.status = NEW.status THEN
        RETURN NEW;
    END IF;
    IF NOT (CASE OLD.status
        WHEN 'OPEN' THEN NEW.status = 'CLOSED'
        WHEN 'CLOSED' THEN NEW.status = 'INPUTS_PROCESSED'
        WHEN 'INPUTS_PROCESSED' THEN NEW.status = 'CLAIM_COMPUTED'
        WHEN 'CLAIM_COMPUTED' THEN NEW.status IN (
            'CLAIM_SUBMITTED', 'CLAIM_WON', 'CLAIM_STAGED', 'CLAIM_ACCEPTED', 'CLAIM_LOST', 'CLAIM_NO_WINNER')
        WHEN 'CLAIM_SUBMITTED' THEN NEW.status IN ('CLAIM_WON', 'CLAIM_STAGED', 'CLAIM_ACCEPTED', 'CLAIM_LOST', 'CLAIM_NO_WINNER')
        WHEN 'CLAIM_WON' THEN NEW.status IN ('CLAIM_STAGED', 'CLAIM_ACCEPTED', 'CLAIM_LOST')
        WHEN 'CLAIM_STAGED' THEN NEW.status IN ('CLAIM_ACCEPTED', 'CLAIM_LOST')
        ELSE false
    END) THEN
        RAISE EXCEPTION 'invalid epoch status transition: % -> %', OLD.status, NEW.status;
    END IF;
    IF NEW.status IN ('CLAIM_COMPUTED', 'CLAIM_SUBMITTED') THEN
        SELECT a.consensus_type INTO app_consensus FROM application a WHERE a.id = NEW.application_id;
        IF NEW.status = 'CLAIM_COMPUTED' AND app_consensus = 'PRT'
           AND (NEW.commitment IS NULL OR NEW.commitment_proof IS NULL) THEN
            RAISE EXCEPTION 'CLAIM_COMPUTED for PRT requires commitment and commitment proof';
        END IF;
        IF NEW.status = 'CLAIM_SUBMITTED' AND app_consensus NOT IN ('PRT', 'QUORUM') THEN
            RAISE EXCEPTION 'epoch status % is unavailable for consensus %', NEW.status, app_consensus;
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "epoch_status_transition_check"
    BEFORE UPDATE OF "status", "calculated_outputs_root", "commitment", "commitment_proof", "foreclosed",
      "submitted_at_block", "submitted_transaction_hash", "chain_machine_hash", "chain_outputs_root",
      "staged_at_block", "staged_transaction_hash", "accepted_at_block", "accepted_transaction_hash" ON "epoch"
    FOR EACH ROW
    EXECUTE FUNCTION enforce_epoch_status_transition();

CREATE FUNCTION enforce_epoch_consensus_requirements() RETURNS trigger AS $$
DECLARE
    app_consensus "Consensus";
BEGIN
    SELECT a."consensus_type" INTO app_consensus FROM "application" a WHERE a."id" = NEW."application_id";
    IF app_consensus IS DISTINCT FROM 'PRT' THEN
        IF NEW."status" IN ('CLAIM_WON', 'CLAIM_NO_WINNER') THEN
            RAISE EXCEPTION 'epoch status % is available only for PRT', NEW."status";
        END IF;
        IF NEW."submitted_at_block" IS NULL THEN
            RAISE EXCEPTION 'epoch status % requires the submission for consensus other than PRT', NEW."status"
                USING ERRCODE = 'check_violation', CONSTRAINT = 'epoch_matching_submission_check';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- This trigger follows epoch_status_transition_check to preserve the error cause.
CREATE TRIGGER "epoch_submission_requirement_check"
    BEFORE INSERT OR UPDATE OF "status", "submitted_at_block", "submitted_transaction_hash", "application_id" ON "epoch"
    FOR EACH ROW WHEN (NEW."status" IN ('CLAIM_WON', 'CLAIM_NO_WINNER')
        OR (NEW."status" IN ('CLAIM_STAGED', 'CLAIM_ACCEPTED') AND NEW."submitted_at_block" IS NULL))
    EXECUTE FUNCTION enforce_epoch_consensus_requirements();

-- The advancer records the absorbing machine state for the stop and its suffix.
ALTER TABLE "epoch" ADD COLUMN "machine_stopped" BOOLEAN NOT NULL DEFAULT false;

CREATE FUNCTION enforce_epoch_machine_stop() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'cannot clear machine_stopped on an epoch';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "epoch_machine_stop_check"
    BEFORE UPDATE OF "machine_stopped" ON "epoch"
    FOR EACH ROW WHEN (OLD.machine_stopped AND NOT NEW.machine_stopped)
    EXECUTE FUNCTION enforce_epoch_machine_stop();

CREATE TABLE "input"
(
    "epoch_application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "index" uint64 NOT NULL,
    "block_number" uint64 NOT NULL,
    "raw_data" BYTEA NOT NULL,
    "status" "InputCompletionStatus" NOT NULL,
    "exception_data" BYTEA,
    "machine_hash" hash,
    "tx_buffer_data_block" hash,
    "transaction_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "snapshot_uri" VARCHAR(4096),
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Each 32-byte sibling is in leaf-to-root order. The proof opens the rightmost
    -- leaf (machine_hash) of the last sampled bundle of an input without padding.
    "final_bundle_sibling_hashes" BYTEA,
    CONSTRAINT "input_exception_data_check" CHECK (
        ("status" = 'EXCEPTION' AND "exception_data" IS NOT NULL)
        OR
        ("status" <> 'EXCEPTION' AND "exception_data" IS NULL)
    ),
    CONSTRAINT "input_pkey" PRIMARY KEY ("epoch_application_id", "index"),
    -- The state_hashes foreign key references this exact three-column key
    -- to verify that the input belongs to the stated epoch. A plain index
    -- cannot replace the unique key required by that foreign key.
    CONSTRAINT "input_epoch_index_unique" UNIQUE ("epoch_application_id", "epoch_index", "index"),
    CONSTRAINT "input_application_id_tx_hash_log_index_unique" UNIQUE ("epoch_application_id", "transaction_hash", "log_index"),
    CONSTRAINT "input_snapshot_completion_check" CHECK (
        "snapshot_uri" IS NULL OR "status" IN ('ACCEPTED', 'REJECTED')
    ),
    CONSTRAINT "input_completed_hashes_check" CHECK (
        ("status" = 'NONE' AND "machine_hash" IS NULL AND "tx_buffer_data_block" IS NULL)
        OR
        ("status" <> 'NONE' AND "machine_hash" IS NOT NULL AND "tx_buffer_data_block" IS NOT NULL)
    ),
    -- Root log2step 29–38 gives 15–6 siblings, or 480–192 bytes.
    CONSTRAINT "input_final_bundle_sibling_hashes_check" CHECK (
        "final_bundle_sibling_hashes" IS NULL
        OR ("status" <> 'NONE'
            AND octet_length("final_bundle_sibling_hashes") BETWEEN 192 AND 480
            AND octet_length("final_bundle_sibling_hashes") % 32 = 0)
    ),
    CONSTRAINT "input_epoch_id_fkey" FOREIGN KEY ("epoch_application_id", "epoch_index") REFERENCES "epoch"("application_id", "index") ON DELETE CASCADE
);

CREATE INDEX "input_block_number_idx" ON "input"("epoch_application_id", "block_number");
CREATE INDEX "input_status_idx" ON "input"("epoch_application_id", "status");
CREATE INDEX "input_unprocessed_idx" ON "input"("epoch_application_id", "epoch_index", "index")
    WHERE "status" = 'NONE';

CREATE INDEX "input_snapshot_idx" ON "input"("epoch_application_id", "index")
    WHERE "snapshot_uri" IS NOT NULL;

CREATE INDEX "input_sender_idx" ON "input" ("epoch_application_id", substring("raw_data" FROM 81 FOR 20));

-- The input table has a hot update pattern: status changes from NONE to a
-- terminal value on every processed input. Lower the autovacuum threshold so
-- dead tuples (and the shrinking partial index) are reclaimed promptly.
ALTER TABLE "input" SET (autovacuum_vacuum_scale_factor = 0.02);

CREATE FUNCTION enforce_input_completion_immutability()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD.snapshot_uri IS NOT NULL AND NEW.snapshot_uri IS NOT NULL
        AND OLD.snapshot_uri IS DISTINCT FROM NEW.snapshot_uri THEN
        RAISE EXCEPTION 'cannot replace an input snapshot reference'
            USING ERRCODE = 'check_violation';
    END IF;

    IF OLD.status <> 'NONE' AND (
        NEW.epoch_application_id IS DISTINCT FROM OLD.epoch_application_id
        OR NEW.epoch_index IS DISTINCT FROM OLD.epoch_index
        OR NEW.index IS DISTINCT FROM OLD.index
        OR NEW.raw_data IS DISTINCT FROM OLD.raw_data
        OR NEW.status IS DISTINCT FROM OLD.status
        OR NEW.exception_data IS DISTINCT FROM OLD.exception_data
        OR NEW.machine_hash IS DISTINCT FROM OLD.machine_hash
        OR NEW.tx_buffer_data_block IS DISTINCT FROM OLD.tx_buffer_data_block
        OR NEW.final_bundle_sibling_hashes IS DISTINCT FROM OLD.final_bundle_sibling_hashes
    ) THEN
        RAISE EXCEPTION
            'completed input result is immutable';
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "input_completion_immutability_check"
    BEFORE UPDATE OF "epoch_application_id", "epoch_index", "index", "raw_data",
        "status", "exception_data", "machine_hash", "tx_buffer_data_block", "snapshot_uri",
        "final_bundle_sibling_hashes" ON "input"
    FOR EACH ROW
    EXECUTE FUNCTION enforce_input_completion_immutability();

CREATE TRIGGER "input_set_updated_at" BEFORE UPDATE ON "input"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

-- The stored input indexes of an application are 0 to n - 1. With the primary
-- key, a new row with an index that is not above MAX(index) + 1 keeps that
-- rule, and a replay of a stored row passes. The probe is MAX and not "row
-- index - 1 exists": the first scan of a new database inserts many inputs in
-- one transaction, before statistics exist. The equality probe can then use
-- another index on epoch_application_id and read all the inputs of the
-- application for each row. MAX uses a backward scan of input_pkey also
-- without statistics.
CREATE FUNCTION enforce_input_index_contiguity() RETURNS trigger AS $$
DECLARE next_index numeric;
BEGIN
    SELECT COALESCE(MAX(p."index") + 1, 0) INTO next_index FROM "input" p
    WHERE p."epoch_application_id" = NEW."epoch_application_id";
    IF NEW."index" > next_index THEN
        RAISE EXCEPTION 'input % of application % is after the next input %',
            NEW."index", NEW."epoch_application_id", next_index
            USING ERRCODE = 'check_violation', CONSTRAINT = 'input_index_contiguous';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "input_index_contiguity_check" BEFORE INSERT ON "input"
    FOR EACH ROW WHEN (NEW."index" > 0) EXECUTE FUNCTION enforce_input_index_contiguity();

CREATE FUNCTION enforce_prt_child_computation_immutability()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% row is immutable', TG_TABLE_NAME USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TABLE "prt_root_entry_samples"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "input_index" uint64 NOT NULL,
    "bundle_index" uint64 NOT NULL CHECK ("bundle_index" < 16777216),
    "payload" BYTEA STORAGE MAIN NOT NULL CHECK (
        octet_length("payload") IN (2048, 4096, 8192, 16384, 32768, 65536, 131072, 262144, 524288, 1048576)
    ),
    PRIMARY KEY ("application_id", "epoch_index", "input_index", "bundle_index"),
    FOREIGN KEY ("application_id", "epoch_index", "input_index")
        REFERENCES "input"("epoch_application_id", "epoch_index", "index") ON DELETE CASCADE
);

CREATE TRIGGER "prt_root_entry_samples_immutability_check" BEFORE UPDATE ON "prt_root_entry_samples"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

CREATE TABLE "output"
(
    "input_epoch_application_id" int4 NOT NULL,
    "input_index" uint64 NOT NULL,
    "index" uint64 NOT NULL,
    "raw_data" BYTEA NOT NULL,
    "hash" hash,
    "output_hashes_siblings" BYTEA[],
    "execution_block" uint64,
    "execution_transaction_hash" hash,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "output_pkey" PRIMARY KEY ("input_epoch_application_id", "index"),
    CONSTRAINT "output_input_id_fkey" FOREIGN KEY ("input_epoch_application_id",  "input_index") REFERENCES "input"("epoch_application_id", "index") ON DELETE CASCADE,
    CONSTRAINT "output_hashes_siblings_length_check" CHECK (check_hash_siblings("output_hashes_siblings"))
);

CREATE INDEX "output_raw_data_type_idx" ON "output" ("input_epoch_application_id", substring("raw_data" FROM 1 FOR 4));

CREATE INDEX "output_input_index_idx" ON "output" ("input_epoch_application_id", "input_index", "index");

CREATE INDEX "output_raw_data_address_idx" ON "output" ("input_epoch_application_id", substring("raw_data" FROM 17 FOR 20))
WHERE SUBSTRING("raw_data" FROM 1 FOR 4) IN (
    E'\\x10321e8b',  -- DelegateCallVoucher
    E'\\x237a816f'   -- Voucher
);

-- Serves GetNumberOfPendingExecutableOutputs and pending-voucher list queries
-- without scanning the application's full output history.
CREATE INDEX "output_pending_voucher_idx" ON "output" ("input_epoch_application_id")
WHERE "execution_transaction_hash" IS NULL AND SUBSTRING("raw_data" FROM 1 FOR 4) IN (
    E'\\x10321e8b',  -- DelegateCallVoucher
    E'\\x237a816f'   -- Voucher
);

-- Serves GetNumberOfExecutedOutputs without scanning the application's full
-- output history. Outputs enter this index only after execution is observed.
CREATE INDEX "output_executed_idx" ON "output" ("input_epoch_application_id")
WHERE "execution_transaction_hash" IS NOT NULL;

CREATE TRIGGER "output_set_updated_at" BEFORE UPDATE ON "output"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

-- A later data migration that must update these columns disables this trigger in its own transaction.
CREATE FUNCTION enforce_output_immutability()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'output identity or raw data is immutable' USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "output_immutability_check"
BEFORE UPDATE OF "input_epoch_application_id", "input_index", "index", "raw_data" ON "output"
FOR EACH ROW EXECUTE FUNCTION enforce_output_immutability();

-- Withdrawal rows are append-only for the lifetime of an application: they are
-- inserted as the evmreader scans Withdrawal events and are never updated or
-- deleted (except by ON DELETE CASCADE when the whole application is removed).
-- The post-foreclosure withdrawal scanner relies on this — it uses the row
-- COUNT(*) (GetNumberOfWithdrawals) as the previous on-chain withdrawal counter
-- to seed its monotonic search. Deleting a row would make that count disagree
-- with the chain counter and trip the corruption guard. Do not add an UPDATE or
-- DELETE path for individual withdrawal rows.
CREATE TABLE "withdrawal"
(
    "application_id" INT NOT NULL,
    "account_index" uint64 NOT NULL,
    "account" BYTEA NOT NULL,
    "output" BYTEA NOT NULL,
    "block_number" uint64 NOT NULL,
    "transaction_hash" hash NOT NULL,
    "log_index" INT NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "withdrawal_pkey" PRIMARY KEY ("application_id", "account_index"),
    CONSTRAINT "withdrawal_application_id_fkey" FOREIGN KEY ("application_id") REFERENCES "application"("id") ON DELETE CASCADE
);

CREATE INDEX "withdrawal_block_number_idx" ON "withdrawal" ("application_id", "block_number");

CREATE TRIGGER "withdrawal_set_updated_at" BEFORE UPDATE ON "withdrawal"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "report"
(
    "input_epoch_application_id" int4 NOT NULL,
    "input_index" uint64 NOT NULL,
    "index" uint64 NOT NULL,
    "raw_data" BYTEA NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "report_pkey" PRIMARY KEY ("input_epoch_application_id", "index"),
    CONSTRAINT "report_input_id_fkey" FOREIGN KEY ("input_epoch_application_id", "input_index") REFERENCES "input"("epoch_application_id", "index") ON DELETE CASCADE
);

CREATE INDEX "report_input_index_idx" ON "report" ("input_epoch_application_id", "input_index", "index");

CREATE TRIGGER "report_set_updated_at" BEFORE UPDATE ON "report"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "node_config"
(
    "key" VARCHAR(255) PRIMARY KEY,
    "value" jsonb NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO "node_config" ("key", "value")
    VALUES ('snapshot_database_id', to_jsonb(gen_random_uuid()));

CREATE TRIGGER "config_set_updated_at" BEFORE UPDATE ON "node_config"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE DOMAIN uint256 AS NUMERIC CHECK (
    VALUE >= 0 AND VALUE = trunc(VALUE) AND VALUE <=
    115792089237316195423570985008687907853269984665640564039457584007913129639935
);

CREATE TYPE "TournamentKind" AS ENUM (
    'LEAF',
    'NON_LEAF'
);

CREATE TYPE "TournamentStandingState" AS ENUM (
    'MATCHES_ACTIVE',
    'AWAITING_CLOSURE',
    'ROOT_WINNER',
    'ROOT_FAILED',
    'INNER_WINNER',
    'INNER_ELIMINABLE_NO_WINNER',
    'INNER_ELIMINABLE_WINNER_EXPIRED'
);

CREATE TYPE "MatchPhase" AS ENUM (
    'UNINITIALIZED',
    'BISECTING',
    'READY_TO_SEAL',
    'SEALED'
);

CREATE TYPE "CommitmentSide" AS ENUM (
    'ONE',
    'TWO'
);

CREATE TYPE "MatchTimeoutOutcome" AS ENUM (
    'NONE',
    'ONE_WINS',
    'TWO_WINS',
    'ELIMINATE_BOTH'
);

CREATE TYPE "InnerTournamentDisposition" AS ENUM (
    'UNSETTLED',
    'WINNER',
    'ELIMINABLE'
);

CREATE TYPE "BondDisposition" AS ENUM (
    'TOURNAMENT_RUNNING',
    'NO_WINNER',
    'RECOVERABLE',
    'RECOVERED'
);

CREATE TYPE "BondEventType" AS ENUM (
    'PARTIAL_BOND_REFUND',
    'BOND_RECOVERED'
);

-- Tournament, commitment, and match views describe current state at their
-- as_of_block. These rows are not a historical snapshot API. Event facts are
-- immutable and are published atomically with each current-state window.
CREATE TYPE "PRTChildAttemptMode" AS ENUM ('INCREMENTAL', 'CONTINUOUS');
CREATE TYPE "PRTChildAttemptCheck" AS ENUM
    ('NONE', 'INITIAL', 'POSITION', 'SPLICE', 'FINAL',
     'LAST_PERIOD_ROOT', 'LAST_LEAF', 'CHUNK_CONFLICT', 'INVALID_PREFIX');

CREATE TABLE "prt_child_attempt"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "attempt" int4 NOT NULL CHECK ("attempt" >= 1),
    "initial_hash" hash NOT NULL,
    "final_state_hash" hash NOT NULL,
    "mode" "PRTChildAttemptMode" NOT NULL,
    "failed_check" "PRTChildAttemptCheck" NOT NULL DEFAULT 'NONE',
    "failed_session" uuid,
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle", "attempt"),
    UNIQUE ("application_id", "epoch_index", "base_cycle", "initial_hash", "final_state_hash", "mode"),
    UNIQUE ("application_id", "epoch_index", "base_cycle", "attempt", "initial_hash", "final_state_hash", "failed_check"),
    FOREIGN KEY ("application_id", "epoch_index") REFERENCES "epoch"("application_id", "index") ON DELETE CASCADE,
    CONSTRAINT "prt_child_attempt_only_incremental_fails" CHECK ("mode" = 'INCREMENTAL' OR "failed_check" = 'NONE'),
    CONSTRAINT "prt_child_attempt_failure_session" CHECK (("failed_check" IN ('NONE', 'INVALID_PREFIX')) = ("failed_session" IS NULL))
);

CREATE TABLE "prt_child_session"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "attempt" int4 NOT NULL,
    "session" uuid NOT NULL,
    "server_sha256" hash,
    "pristine_hash" hash,
    "library_version" uint64,
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle", "attempt", "session"),
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt")
        REFERENCES "prt_child_attempt"("application_id", "epoch_index", "base_cycle", "attempt") ON DELETE CASCADE
);

ALTER TABLE "prt_child_attempt"
    ADD CONSTRAINT "prt_child_attempt_failed_session_fkey"
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt", "failed_session")
    REFERENCES "prt_child_session"("application_id", "epoch_index", "base_cycle", "attempt", "session");

-- Verified local computation for one position in a two-level
-- PRT table. These rows do not assert that a join happened on chain.
CREATE TABLE "prt_child_opening"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "root" hash NOT NULL,
    "left_node" hash NOT NULL,
    "right_node" hash NOT NULL,
    "initial_hash" hash NOT NULL,
    "final_state_hash" hash NOT NULL,
    "server_sha256" hash,
    "pristine_hash" hash,
    "library_version" uint64,
    "attempt" int4 NOT NULL,
    "proof_session" uuid NOT NULL,
    "attempt_failed_check" "PRTChildAttemptCheck" NOT NULL DEFAULT 'NONE' CHECK ("attempt_failed_check" = 'NONE'),
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle"),
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt",
                 "initial_hash", "final_state_hash", "attempt_failed_check")
        REFERENCES "prt_child_attempt"("application_id", "epoch_index", "base_cycle", "attempt",
                                      "initial_hash", "final_state_hash", "failed_check") ON DELETE CASCADE,
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt", "proof_session")
        REFERENCES "prt_child_session"("application_id", "epoch_index", "base_cycle", "attempt", "session")
);

-- An ordered block of period roots from one child computation attempt.
CREATE TABLE "prt_child_period_chunk"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "attempt" int4 NOT NULL,
    "chunk_index" int4 NOT NULL CHECK ("chunk_index" >= 0),
    "periods" BYTEA NOT NULL CHECK (octet_length("periods") >= 32 AND octet_length("periods") % 32 = 0),
    "span_root" hash NOT NULL,
    "end_state_hash" hash NOT NULL,
    "session" uuid NOT NULL,
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle", "attempt", "chunk_index"),
    CONSTRAINT "prt_child_period_chunk_attempt_fkey" FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt")
        REFERENCES "prt_child_attempt"("application_id", "epoch_index", "base_cycle", "attempt") ON DELETE CASCADE,
    CONSTRAINT "prt_child_period_chunk_session_fkey" FOREIGN KEY ("application_id", "epoch_index", "base_cycle", "attempt", "session")
        REFERENCES "prt_child_session"("application_id", "epoch_index", "base_cycle", "attempt", "session")
);

CREATE FUNCTION enforce_prt_child_attempt_mark()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD."failed_check" <> 'NONE' OR NEW."failed_check" = 'NONE'
       OR (NEW."application_id", NEW."epoch_index", NEW."base_cycle", NEW."attempt",
           NEW."initial_hash", NEW."final_state_hash", NEW."mode")
          IS DISTINCT FROM
          (OLD."application_id", OLD."epoch_index", OLD."base_cycle", OLD."attempt",
           OLD."initial_hash", OLD."final_state_hash", OLD."mode") THEN
        RAISE EXCEPTION 'child attempt permits only its first failed check'
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "prt_child_attempt_mark_only" BEFORE UPDATE ON "prt_child_attempt"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_attempt_mark();

CREATE TRIGGER "prt_child_opening_immutability_check" BEFORE UPDATE ON "prt_child_opening"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

CREATE TRIGGER "prt_child_period_chunk_immutability_check" BEFORE UPDATE ON "prt_child_period_chunk"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

CREATE TRIGGER "prt_child_session_immutability_check" BEFORE UPDATE ON "prt_child_session"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

-- The lower 20 levels of the join proof belong to one publication.
CREATE TABLE "prt_child_join_proof"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "payload" BYTEA NOT NULL CHECK (octet_length("payload") = 640),
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle"),
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle")
        REFERENCES "prt_child_opening"("application_id", "epoch_index", "base_cycle") ON DELETE CASCADE
);

CREATE TABLE "prt_opened_child_period"
(
    "application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "period_index" uint64 NOT NULL,
    "payload" BYTEA NOT NULL CHECK (octet_length("payload") BETWEEN 16 AND 33554448),
    PRIMARY KEY ("application_id", "epoch_index", "base_cycle", "period_index"),
    FOREIGN KEY ("application_id", "epoch_index", "base_cycle")
        REFERENCES "prt_child_opening"("application_id", "epoch_index", "base_cycle") ON DELETE CASCADE
);

CREATE TRIGGER "prt_child_join_proof_immutability_check" BEFORE UPDATE ON "prt_child_join_proof"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

CREATE TRIGGER "prt_opened_child_period_immutability_check" BEFORE UPDATE ON "prt_opened_child_period"
FOR EACH ROW EXECUTE FUNCTION enforce_prt_child_computation_immutability();

-- Check the result at commit so joint publication and cascades can finish.
CREATE FUNCTION require_prt_child_join_proof()
RETURNS TRIGGER AS $$
DECLARE
    publication record;
BEGIN
    IF TG_OP = 'INSERT' THEN
        publication := NEW;
    ELSE
        publication := OLD;
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.prt_child_opening o
        JOIN public.epoch e ON (e.application_id, e.index) = (o.application_id, o.epoch_index)
        WHERE (o.application_id, o.epoch_index, o.base_cycle) =
              (publication.application_id, publication.epoch_index, publication.base_cycle)
          AND e.status NOT IN ('CLAIM_ACCEPTED', 'CLAIM_LOST', 'CLAIM_NO_WINNER')
          AND NOT EXISTS (
              SELECT 1 FROM public.prt_child_join_proof p
              WHERE (p.application_id, p.epoch_index, p.base_cycle) = (o.application_id, o.epoch_index, o.base_cycle)
          )
    ) THEN
        RAISE EXCEPTION 'live child opening requires its join proof'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'prt_child_opening_requires_proof';
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER "prt_child_opening_requires_proof"
AFTER INSERT ON "prt_child_opening" DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION require_prt_child_join_proof();

CREATE CONSTRAINT TRIGGER "prt_child_proof_delete_requires_opening_check"
AFTER DELETE ON "prt_child_join_proof" DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION require_prt_child_join_proof();

CREATE TABLE "tournaments"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "address" ethereum_address NOT NULL,
    "parent_tournament_address" ethereum_address,
    "parent_match_id_hash" hash,
    "max_level" INT NOT NULL CHECK("max_level" > 0),
    "level" INT NOT NULL CHECK("level" >= 0),
    "log2step" INT NOT NULL CHECK("log2step" >= 0),
    "height" INT NOT NULL CHECK("height" >= 0),
    "initial_hash" hash NOT NULL,
    "base_cycle" uint256 NOT NULL,
    "kind" "TournamentKind" NOT NULL,
    "start_instant" uint64 NOT NULL,
    "allowance" uint64 NOT NULL,
    "bond_value" uint256 NOT NULL CHECK ("bond_value" > 0),
    "contested_final_state_one" hash,
    "contested_final_state_two" hash,
    "creation_block_number" uint64,
    "creation_tx_hash" hash,
    "creation_log_index" uint64,
    "as_of_block" uint64 NOT NULL,
    "standing" "TournamentStandingState" NOT NULL,
    "accepts_joins" BOOLEAN NOT NULL,
    "candidate" hash,
    "winner_commitment" hash,
    "final_state_hash" hash,
    "finished_at_block" uint64 NOT NULL DEFAULT 0,
    "parent_commitment" hash,
    "winner_expires_at" uint64 NOT NULL,
    "inner_disposition" "InnerTournamentDisposition",
    "inner_parent_commitment" hash,
    "inner_paused_allowance" uint64,
    "bond_disposition" "BondDisposition" NOT NULL,
    "bond_claimer" ethereum_address,
    "bond_payment" uint256,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "tournaments_pkey" PRIMARY KEY ("application_id","epoch_index","address"),
    CONSTRAINT "tournaments_epoch_fkey"    FOREIGN KEY ("application_id","epoch_index")
      REFERENCES "epoch"("application_id","index")
      ON DELETE CASCADE,
    CONSTRAINT "chk_tournament_root_parent"
      CHECK (
        ("level" = 0 AND "parent_tournament_address" IS NULL AND "parent_match_id_hash" IS NULL)
        OR
        ("level" > 0 AND "parent_tournament_address" IS NOT NULL AND "parent_match_id_hash" IS NOT NULL)
      ),
    CONSTRAINT "tournaments_max_level_gt_level_check" CHECK ("max_level" > "level"),
    CONSTRAINT "tournaments_creation_block_check" CHECK ("creation_block_number" = "start_instant"),
    CONSTRAINT "tournaments_creation_event_check" CHECK (
      ("level" = 0 AND num_nonnulls("creation_block_number", "creation_tx_hash", "creation_log_index") = 0)
      OR
      ("level" > 0 AND num_nonnulls("creation_block_number", "creation_tx_hash", "creation_log_index") = 3)
    ),
    CONSTRAINT "tournaments_nested_dispute_check" CHECK (
      ("level" = 0 AND num_nonnulls("contested_final_state_one", "contested_final_state_two") = 0)
      OR
      ("level" > 0 AND num_nonnulls("contested_final_state_one", "contested_final_state_two") = 2)
    ),
    CONSTRAINT "tournaments_current_winner_check" CHECK (
      ("standing" IN ('ROOT_WINNER', 'INNER_WINNER') AND "candidate" IS NOT NULL
        AND "winner_commitment" IS NOT NULL AND "winner_commitment" = "candidate" AND "final_state_hash" IS NOT NULL)
      OR
      ("standing" NOT IN ('ROOT_WINNER', 'INNER_WINNER') AND "winner_commitment" IS NULL AND "final_state_hash" IS NULL)
    ),
    CONSTRAINT "tournaments_current_result_check" CHECK (
      ("standing" IN ('MATCHES_ACTIVE', 'AWAITING_CLOSURE') AND "finished_at_block" = 0)
      OR
      ("standing" NOT IN ('MATCHES_ACTIVE', 'AWAITING_CLOSURE') AND "finished_at_block" > 0
        AND "finished_at_block" <= "as_of_block")
    ),
    CONSTRAINT "tournaments_inner_winner_check" CHECK (
      ("standing" = 'INNER_WINNER' AND "level" > 0 AND "parent_commitment" IS NOT NULL
        AND "winner_expires_at" > "as_of_block")
      OR
      ("standing" <> 'INNER_WINNER' AND "parent_commitment" IS NULL AND "winner_expires_at" = 0)
    ),
    CONSTRAINT "tournaments_standing_level_check" CHECK (
      ("level" = 0 AND "standing" IN ('MATCHES_ACTIVE', 'AWAITING_CLOSURE', 'ROOT_WINNER', 'ROOT_FAILED'))
      OR
      ("level" > 0 AND "standing" NOT IN ('ROOT_WINNER', 'ROOT_FAILED'))
    ),
    CONSTRAINT "tournaments_inner_result_check" CHECK (
      ("level" = 0 AND num_nonnulls("inner_disposition", "inner_parent_commitment", "inner_paused_allowance") = 0)
      OR
      ("level" > 0 AND "inner_disposition" IS NOT NULL AND "inner_paused_allowance" IS NOT NULL AND (
        ("inner_disposition" = 'WINNER' AND "inner_parent_commitment" IS NOT NULL AND "inner_paused_allowance" > 0)
        OR
        ("inner_disposition" <> 'WINNER' AND "inner_parent_commitment" IS NULL AND "inner_paused_allowance" = 0)
      ))
    ),
    CONSTRAINT "tournaments_bond_recovery_check" CHECK (
      ("bond_disposition" = 'RECOVERABLE' AND "bond_claimer" IS NOT NULL AND "bond_payment" IS NOT NULL)
      OR
      ("bond_disposition" <> 'RECOVERABLE' AND "bond_claimer" IS NULL AND "bond_payment" IS NULL)
    ),
    CONSTRAINT "tournaments_creation_event_key" UNIQUE ("application_id", "creation_tx_hash", "creation_log_index")
);

CREATE UNIQUE INDEX "unique_root_per_epoch_idx"
  ON "tournaments"("application_id","epoch_index")
  WHERE "level" = 0;

-- Recovery scans need only this signer's unpaid roots, not all accepted history.
CREATE INDEX "tournaments_recoverable_root_idx"
  ON "tournaments"("application_id","bond_claimer","epoch_index")
  WHERE "level" = 0 AND "bond_disposition" = 'RECOVERABLE';

-- A tournament address identifies one epoch within an application. This key
-- also supports tournament lookups that do not specify an epoch.
CREATE UNIQUE INDEX "tournaments_address_idx"
  ON "tournaments"("application_id","address");

CREATE INDEX "tournaments_parent_match_nonroot_idx"
  ON "tournaments"("application_id","epoch_index","parent_tournament_address","parent_match_id_hash")
  WHERE "level" > 0;

CREATE TRIGGER "tournaments_set_updated_at"
BEFORE UPDATE ON "tournaments"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "commitments"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "tournament_address" ethereum_address NOT NULL,
    "commitment" hash NOT NULL,
    "final_state_hash" hash NOT NULL,
    "submitter_address" ethereum_address NOT NULL,
    "block_number" uint64 NOT NULL,
    "tx_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "as_of_block" uint64 NOT NULL,
    "claimer" ethereum_address NOT NULL,
    "clock_running" BOOLEAN NOT NULL,
    "clock_deadline" uint64 NOT NULL,
    "clock_allowance" uint64 NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "commitments_pkey"
      PRIMARY KEY ("application_id","epoch_index","tournament_address","commitment"),
    CONSTRAINT "commitments_event_key" UNIQUE ("application_id", "tx_hash", "log_index"),
    CONSTRAINT "commitments_paused_clock_check" CHECK ("clock_running" OR "clock_deadline" = 0),
    CONSTRAINT "commitments_tournament_fkey"
      FOREIGN KEY ("application_id","epoch_index","tournament_address")
      REFERENCES "tournaments"("application_id","epoch_index","address")
      ON DELETE CASCADE
);

CREATE TRIGGER "commitments_set_updated_at"
BEFORE UPDATE ON "commitments"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "matches"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "tournament_address" ethereum_address NOT NULL,
    "id_hash" hash NOT NULL,
    "commitment_one" hash NOT NULL,
    "commitment_two" hash NOT NULL,
    "left_of_two" hash NOT NULL,
    "block_number" uint64 NOT NULL,
    "tx_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "eliminable_at" uint64 NOT NULL,
    "responder_deadline" uint64 NOT NULL,
    "seal_eliminable_at" uint64,
    "seal_agree_state" hash,
    "seal_divergence_position" uint256,
    "seal_final_state_one" hash,
    "seal_final_state_two" hash,
    "seal_deadline_one" uint64,
    "seal_deadline_two" uint64,
    "seal_block_number" uint64,
    "seal_tx_hash" hash,
    "seal_log_index" uint64,
    "as_of_block" uint64 NOT NULL,
    "phase" "MatchPhase" NOT NULL,
    "timeout_outcome" "MatchTimeoutOutcome" NOT NULL,
    "deferred_charge" uint64 NOT NULL,
    "revealing_parent" hash,
    "waiting_left" hash,
    "waiting_right" hash,
    "segment_start_position" uint256,
    "segment_start_cycle" uint256,
    "current_height" uint64,
    "responder" "CommitmentSide",
    "agree_state" hash,
    "divergence_position" uint256,
    "divergence_cycle" uint256,
    "final_state_one" hash,
    "final_state_two" hash,
    "winner" "WinnerCommitment" NOT NULL,
    "deletion_reason" "MatchDeletionReason" NOT NULL,
    "deletion_block_number" uint64 NOT NULL DEFAULT 0,
    "deletion_tx_hash" hash,
    "deletion_log_index" uint64,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "matches_pkey"
      PRIMARY KEY ("application_id","epoch_index","tournament_address","id_hash"),

    CONSTRAINT "matches_deletion_columns_set_together" CHECK (
        ("deletion_reason" = 'NOT_DELETED' AND "deletion_block_number" = 0
          AND "deletion_tx_hash" IS NULL AND "deletion_log_index" IS NULL)
        OR
        ("deletion_reason" <> 'NOT_DELETED' AND "deletion_block_number" > 0
          AND "deletion_tx_hash" IS NOT NULL AND "deletion_log_index" IS NOT NULL)
    ),

    CONSTRAINT "matches_creation_schedule_check" CHECK ("responder_deadline" <= "eliminable_at"),
    CONSTRAINT "matches_seal_tuple_check" CHECK (
      num_nonnulls("seal_eliminable_at", "seal_agree_state", "seal_divergence_position",
        "seal_final_state_one", "seal_final_state_two", "seal_deadline_one", "seal_deadline_two",
        "seal_block_number", "seal_tx_hash", "seal_log_index") IN (0, 10)
    ),
    CONSTRAINT "matches_seal_schedule_check" CHECK ("seal_tx_hash" IS NULL OR
      "seal_eliminable_at" = GREATEST("seal_deadline_one", "seal_deadline_two")),
    CONSTRAINT "matches_sealed_view_check" CHECK ("seal_tx_hash" IS NULL OR "phase" <> 'SEALED' OR (
      "agree_state" IS NOT DISTINCT FROM "seal_agree_state"
      AND "divergence_position" IS NOT DISTINCT FROM "seal_divergence_position"
      AND "final_state_one" IS NOT DISTINCT FROM "seal_final_state_one"
      AND "final_state_two" IS NOT DISTINCT FROM "seal_final_state_two"
    )),
    CONSTRAINT "matches_event_key" UNIQUE ("application_id", "tx_hash", "log_index"),
    CONSTRAINT "matches_seal_event_key" UNIQUE ("application_id", "seal_tx_hash", "seal_log_index"),
    CONSTRAINT "matches_deletion_event_key" UNIQUE ("application_id", "deletion_tx_hash", "deletion_log_index"),
    CONSTRAINT "matches_current_phase_check" CHECK (
      ("phase" IN ('BISECTING', 'READY_TO_SEAL') AND "deletion_reason" = 'NOT_DELETED'
        AND num_nonnulls("revealing_parent", "waiting_left", "waiting_right", "segment_start_position", "segment_start_cycle", "responder") = 6
        AND num_nonnulls("agree_state", "divergence_position", "divergence_cycle", "final_state_one", "final_state_two") = 0
        AND (("phase" = 'BISECTING' AND "current_height" IS NOT NULL)
          OR ("phase" = 'READY_TO_SEAL' AND "current_height" IS NULL)))
      OR
      ("phase" = 'SEALED' AND "deletion_reason" = 'NOT_DELETED'
        AND num_nonnulls("revealing_parent", "waiting_left", "waiting_right", "segment_start_position", "segment_start_cycle", "responder", "current_height") = 0
        AND num_nonnulls("agree_state", "divergence_position", "divergence_cycle", "final_state_one", "final_state_two") = 5)
      OR
      ("phase" = 'UNINITIALIZED' AND "deletion_reason" <> 'NOT_DELETED' AND "timeout_outcome" = 'NONE' AND "deferred_charge" = 0
        AND num_nonnulls("revealing_parent", "waiting_left", "waiting_right", "segment_start_position", "segment_start_cycle", "responder", "current_height",
          "agree_state", "divergence_position", "divergence_cycle", "final_state_one", "final_state_two") = 0)
    ),

    CONSTRAINT "matches_tournament_fkey"
      FOREIGN KEY ("application_id","epoch_index","tournament_address")
      REFERENCES "tournaments"("application_id","epoch_index","address")
      ON DELETE CASCADE,

    CONSTRAINT "matches_one_commitment_fkey"
      FOREIGN KEY ("application_id","epoch_index","tournament_address","commitment_one")
      REFERENCES "commitments"("application_id","epoch_index","tournament_address","commitment")
      ON DELETE CASCADE,

    CONSTRAINT "matches_two_commitment_fkey"
      FOREIGN KEY ("application_id","epoch_index","tournament_address","commitment_two")
      REFERENCES "commitments"("application_id","epoch_index","tournament_address","commitment")
      ON DELETE CASCADE
);

CREATE UNIQUE INDEX "matches_unique_pair_idx"
  ON "matches"("application_id","epoch_index","tournament_address","commitment_one","commitment_two");

CREATE TRIGGER "matches_set_updated_at"
BEFORE UPDATE ON "matches"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

-- Add foreign key from tournaments to matches (parent match)
ALTER TABLE "tournaments"
  ADD CONSTRAINT "tournaments_parent_match_fkey"
  FOREIGN KEY ("application_id","epoch_index","parent_tournament_address","parent_match_id_hash")
  REFERENCES "matches"("application_id","epoch_index","tournament_address","id_hash")
  ON DELETE CASCADE;

CREATE TABLE "match_advances"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "tournament_address" ethereum_address NOT NULL,
    "id_hash" hash NOT NULL,   -- keccak256(abi.encode(one,two))
    "other_parent" hash NOT NULL,
    "left_node" hash NOT NULL,
    "segment_start_position" uint256 NOT NULL,
    "eliminable_at" uint64 NOT NULL,
    "current_height" uint64 NOT NULL,
    "responder_deadline" uint64 NOT NULL,
    "block_number" uint64 NOT NULL,
    "tx_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "match_advances_pkey"
      PRIMARY KEY ("application_id","tx_hash","log_index"),

    CONSTRAINT "match_advances_height_check" CHECK ("current_height" >= 1),
    CONSTRAINT "match_advances_schedule_check" CHECK ("responder_deadline" <= "eliminable_at"),
    CONSTRAINT "match_advances_height_key"
      UNIQUE ("application_id", "epoch_index", "tournament_address", "id_hash", "current_height"),

    CONSTRAINT "match_advances_matches_fkey"
      FOREIGN KEY ("application_id","epoch_index","tournament_address","id_hash")
      REFERENCES "matches"("application_id","epoch_index","tournament_address","id_hash")
      ON DELETE CASCADE
);

CREATE INDEX "match_advances_block_number_idx"
  ON "match_advances"("application_id","epoch_index","tournament_address","id_hash","block_number","log_index","tx_hash");

CREATE TRIGGER "match_advances_set_updated_at"
BEFORE UPDATE ON "match_advances"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "bond_events"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "tournament_address" ethereum_address NOT NULL,
    "type" "BondEventType" NOT NULL,
    "block_number" uint64 NOT NULL,
    "tx_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "recipient" ethereum_address,
    "value" uint256,
    "success" BOOLEAN,
    "commitment" hash,
    "claimer" ethereum_address,
    "payment" uint256,
    "burned" uint256,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "bond_events_pkey" PRIMARY KEY ("application_id", "tx_hash", "log_index"),
    CONSTRAINT "bond_events_tournament_fkey" FOREIGN KEY ("application_id", "epoch_index", "tournament_address")
      REFERENCES "tournaments"("application_id", "epoch_index", "address") ON DELETE CASCADE,
    CONSTRAINT "bond_events_variant_check" CHECK (
      ("type" = 'PARTIAL_BOND_REFUND' AND num_nonnulls("recipient", "value", "success") = 3
        AND num_nonnulls("commitment", "claimer", "payment", "burned") = 0)
      OR
      ("type" = 'BOND_RECOVERED' AND num_nonnulls("recipient", "value", "success") = 0
        AND num_nonnulls("commitment", "claimer", "payment", "burned") = 4)
    )
);

CREATE INDEX "bond_events_application_order_idx"
  ON "bond_events"("application_id", "block_number", "log_index", "tx_hash");

CREATE INDEX "bond_events_tournament_order_idx"
  ON "bond_events"("application_id", "epoch_index", "tournament_address", "block_number", "log_index", "tx_hash");

CREATE TRIGGER "bond_events_set_updated_at" BEFORE UPDATE ON "bond_events"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE TABLE "standing_changes"
(
    "application_id" INT4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "tournament_address" ethereum_address NOT NULL,
    "match_count" uint256 NOT NULL,
    "dangling" hash,
    "parent_commitment" hash,
    "result_at" uint64 NOT NULL,
    "winner_expires_at" uint64 NOT NULL,
    "block_number" uint64 NOT NULL,
    "tx_hash" hash NOT NULL,
    "log_index" uint64 NOT NULL,
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "standing_changes_pkey" PRIMARY KEY ("application_id", "tx_hash", "log_index"),
    CONSTRAINT "standing_changes_tournament_fkey"
      FOREIGN KEY ("application_id", "epoch_index", "tournament_address")
      REFERENCES "tournaments"("application_id", "epoch_index", "address") ON DELETE CASCADE,
    CONSTRAINT "standing_changes_dangling_fkey"
      FOREIGN KEY ("application_id", "epoch_index", "tournament_address", "dangling")
      REFERENCES "commitments"("application_id", "epoch_index", "tournament_address", "commitment") ON DELETE CASCADE,
    CONSTRAINT "standing_changes_live_matches_check" CHECK ("match_count" = 0 OR
      ("result_at" = 0 AND "parent_commitment" IS NULL AND "winner_expires_at" = 0)),
    CONSTRAINT "standing_changes_result_check" CHECK ("match_count" > 0 OR "result_at" > 0),
    CONSTRAINT "standing_changes_winner_check" CHECK (
      ("parent_commitment" IS NULL AND "winner_expires_at" = 0)
      OR ("parent_commitment" IS NOT NULL AND "dangling" IS NOT NULL AND "winner_expires_at" >= "result_at"))
);

CREATE INDEX "standing_changes_tournament_order_idx"
  ON "standing_changes"("application_id", "epoch_index", "tournament_address", "block_number", "log_index", "tx_hash");

CREATE TRIGGER "standing_changes_set_updated_at" BEFORE UPDATE ON "standing_changes"
FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

-- One row of an input's PRT computation-hash collection, in entries. An
-- entry is the Merkle root of 2^k consecutive state-hash samples
-- (k = 44 - application.prt_root_log2_step). machine_hash holds the entry root.
-- "repetitions" counts entries: the rows of one input sum to
-- model.InputHashCollectionCapacity. "index" is the row ordinal within the
-- epoch, not an entry or leaf position; the rows of one input are
-- consecutive and in input order.
-- An input's rows are its sampled entries, each with repetitions 1 (the
-- last one may end with copies of the final state), then a padding row:
-- model.FinalStateEntry(input.machine_hash, k), the root of 2^k copies of the
-- input's final machine hash, repeated over the rest of the input. An input
-- whose sampled entries fill its span has no padding row.
CREATE TABLE "state_hashes"
(
    "input_epoch_application_id" int4 NOT NULL,
    "epoch_index" uint64 NOT NULL,
    "input_index" uint64 NOT NULL,
    "index" uint64 NOT NULL,
    "machine_hash" hash NOT NULL,
    "repetitions" INT8 NOT NULL CHECK ("repetitions" > 0),
    "created_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    "updated_at" TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT "state_hashes_pkey" PRIMARY KEY ("input_epoch_application_id", "epoch_index", "index"),
    CONSTRAINT "state_hashes_input_id_fkey" FOREIGN KEY ("input_epoch_application_id", "epoch_index", "input_index") REFERENCES "input"("epoch_application_id", "epoch_index", "index") ON DELETE CASCADE
);

CREATE INDEX "state_hashes_input_index_idx" ON "state_hashes" ("input_epoch_application_id", "input_index", "index");

-- A later data migration that must update rows disables this trigger in its own transaction.
CREATE FUNCTION enforce_state_hash_immutability()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'state_hashes row is immutable' USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER "state_hashes_immutability_check" BEFORE UPDATE ON "state_hashes"
FOR EACH ROW EXECUTE FUNCTION enforce_state_hash_immutability();

COMMIT;
