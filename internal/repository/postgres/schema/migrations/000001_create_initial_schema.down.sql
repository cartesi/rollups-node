-- (c) Cartesi and individual authors (see AUTHORS)
-- SPDX-License-Identifier: Apache-2.0 (see LICENSE)

BEGIN;

DROP TRIGGER IF EXISTS "state_hashes_immutability_check" ON "state_hashes";
DROP INDEX IF EXISTS "state_hashes_input_index_idx";
DROP TABLE IF EXISTS "state_hashes";
DROP FUNCTION IF EXISTS "enforce_state_hash_immutability";

DROP TABLE IF EXISTS "bond_events";

DROP TRIGGER IF EXISTS "standing_changes_set_updated_at" ON "standing_changes";
DROP INDEX IF EXISTS "standing_changes_tournament_order_idx";
DROP TABLE IF EXISTS "standing_changes";

DROP TRIGGER IF EXISTS "match_advances_set_updated_at" ON "match_advances";
DROP INDEX IF EXISTS "match_advances_block_number_idx";
DROP TABLE IF EXISTS "match_advances";

ALTER TABLE "tournaments" DROP CONSTRAINT "tournaments_parent_match_fkey";

DROP TRIGGER IF EXISTS "matches_set_updated_at" ON "matches";
DROP INDEX IF EXISTS "matches_unique_pair_idx";
DROP TABLE IF EXISTS "matches";

DROP TRIGGER IF EXISTS "commitments_set_updated_at" ON "commitments";
DROP TABLE IF EXISTS "commitments";

DROP TRIGGER IF EXISTS "tournaments_set_updated_at" ON "tournaments";
DROP INDEX IF EXISTS "tournaments_parent_match_nonroot_idx";
DROP INDEX IF EXISTS "tournaments_address_idx";
DROP INDEX IF EXISTS "unique_root_per_epoch_idx";
DROP TABLE IF EXISTS "tournaments";

DROP TRIGGER IF EXISTS "config_set_updated_at" ON "node_config";
DROP TABLE IF EXISTS "node_config";

DROP TRIGGER IF EXISTS "report_set_updated_at" ON "report";
DROP INDEX IF EXISTS "report_input_index_idx";
DROP TABLE IF EXISTS "report";

DROP TRIGGER IF EXISTS "withdrawal_set_updated_at" ON "withdrawal";
DROP INDEX IF EXISTS "withdrawal_block_number_idx";
DROP TABLE IF EXISTS "withdrawal";

DROP TRIGGER IF EXISTS "output_set_updated_at" ON "output";
DROP TRIGGER IF EXISTS "output_immutability_check" ON "output";
DROP INDEX IF EXISTS "output_input_index_idx";
DROP INDEX IF EXISTS "output_pending_voucher_idx";
DROP INDEX IF EXISTS "output_executed_idx";
DROP INDEX IF EXISTS "output_raw_data_address_idx";
DROP INDEX IF EXISTS "output_raw_data_type_idx";
DROP TABLE IF EXISTS "output";
DROP FUNCTION IF EXISTS "enforce_output_immutability";

DROP TRIGGER IF EXISTS "input_index_contiguity_check" ON "input";
DROP TRIGGER IF EXISTS "input_set_updated_at" ON "input";
DROP TRIGGER IF EXISTS "input_completion_immutability_check" ON "input";
DROP INDEX IF EXISTS "input_sender_idx";
DROP INDEX IF EXISTS "input_unprocessed_idx";
DROP INDEX IF EXISTS "input_status_idx";
DROP INDEX IF EXISTS "input_block_number_idx";
DROP TABLE IF EXISTS "prt_root_entry_samples";
DROP TABLE IF EXISTS "input";
DROP FUNCTION IF EXISTS "enforce_input_index_contiguity";
DROP FUNCTION IF EXISTS "enforce_input_completion_immutability";

DROP TRIGGER IF EXISTS "epoch_status_transition_check" ON "epoch";
DROP TRIGGER IF EXISTS "epoch_set_updated_at" ON "epoch";
DROP INDEX IF EXISTS "epoch_unvalidated_idx";
DROP INDEX IF EXISTS "epoch_publishable_candidates_idx";
DROP INDEX IF EXISTS "epoch_status_idx";
DROP INDEX IF EXISTS "epoch_last_block_idx";
DROP INDEX IF EXISTS "epoch_unreconciled_idx";
DROP INDEX IF EXISTS "epoch_unpublished_idx";
DROP TABLE IF EXISTS "prt_opened_child_period";
DROP TABLE IF EXISTS "prt_child_join_proof";
DROP TABLE IF EXISTS "prt_child_opening";
DROP FUNCTION IF EXISTS "require_prt_child_join_proof";
DROP TABLE IF EXISTS "prt_child_period_chunk";
ALTER TABLE IF EXISTS "prt_child_attempt" DROP CONSTRAINT IF EXISTS "prt_child_attempt_failed_session_fkey";
DROP TABLE IF EXISTS "prt_child_session";
DROP TABLE IF EXISTS "prt_child_attempt";
DROP FUNCTION IF EXISTS "enforce_prt_child_attempt_mark";
DROP TYPE IF EXISTS "PRTChildAttemptCheck";
DROP TYPE IF EXISTS "PRTChildAttemptMode";

DROP TABLE IF EXISTS "epoch";
DROP FUNCTION IF EXISTS "enforce_prt_child_computation_immutability";

DROP FUNCTION IF EXISTS "enforce_epoch_status_transition";
DROP FUNCTION IF EXISTS "enforce_epoch_consensus_requirements";
DROP FUNCTION IF EXISTS "enforce_epoch_machine_stop";

DROP TRIGGER IF EXISTS "execution_parameters_set_updated_at" ON "execution_parameters";
DROP TABLE IF EXISTS "execution_parameters";
DROP FUNCTION IF EXISTS "check_snapshot_gap_inputs";

DROP TABLE IF EXISTS "application_verification";
DROP TYPE IF EXISTS "VerificationResult";
DROP TYPE IF EXISTS "VerificationKind";

DROP TRIGGER IF EXISTS "application_validate_status_transition" ON "application";
DROP TRIGGER IF EXISTS "application_set_updated_at" ON "application";
DROP INDEX IF EXISTS "application_foreclosed_idx";
DROP TABLE IF EXISTS "application";
DROP FUNCTION IF EXISTS "enforce_application_registration_immutability";

DROP FUNCTION IF EXISTS "validate_application_status_transition";
DROP FUNCTION IF EXISTS "update_updated_at_column";
DROP FUNCTION IF EXISTS "check_hash_siblings";

DROP TYPE IF EXISTS "WinnerCommitment";
DROP TYPE IF EXISTS "TournamentKind";
DROP TYPE IF EXISTS "TournamentStandingState";
DROP TYPE IF EXISTS "MatchPhase";
DROP TYPE IF EXISTS "CommitmentSide";
DROP TYPE IF EXISTS "MatchTimeoutOutcome";
DROP TYPE IF EXISTS "InnerTournamentDisposition";
DROP TYPE IF EXISTS "BondDisposition";
DROP TYPE IF EXISTS "BondEventType";
DROP TYPE IF EXISTS "MatchDeletionReason";
DROP TYPE IF EXISTS "Consensus";
DROP TYPE IF EXISTS "SnapshotPolicy";
DROP TYPE IF EXISTS "EpochStatus";
DROP TYPE IF EXISTS "DefaultBlock";
DROP TYPE IF EXISTS "InputCompletionStatus";
DROP TYPE IF EXISTS "ApplicationStatus";
DROP DOMAIN IF EXISTS "hash";
DROP DOMAIN IF EXISTS "uint64";
DROP DOMAIN IF EXISTS "uint256";
DROP DOMAIN IF EXISTS "ethereum_address";

COMMIT;
