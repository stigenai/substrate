-- Copyright 2026 The Agent Substrate Authors
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
--     http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.
-- This migration has its own ledger, fork_schema_migrations, and runs before
-- the upstream migrations. The v1.1.0 fork releases created these
-- objects as version 5 of schema_migrations, which upstream v1.2 uses for the
-- ReferencePolicy tables. This migration deletes that row, so upstream's
-- migration 5 still runs. A normal migration must never write a ledger.

-- +goose Up

-- +goose StatementBegin
DO $migration$
DECLARE
    target text := quote_ident(current_schema());
    receipts regclass := to_regclass(target || '.supervisor_terminations');
    reject regprocedure := to_regprocedure(target || '.reject_supervisor_termination_mutation()');
    absent boolean := receipts IS NULL AND reject IS NULL;
    intact boolean;
    policy_objects bigint;
    policy_intact boolean;
    top bigint := 0;
    ledger_ok boolean := true;
BEGIN
    -- The ledger must hold exactly one applied row for each version 0 to top.
    IF to_regclass(target || '.schema_migrations') IS NOT NULL THEN
        SELECT max(version_id),               min(version_id) = 0 AND count(*) = max(version_id) + 1
                   AND count(DISTINCT version_id) = count(*) AND bool_and(is_applied)
        INTO top, ledger_ok
        FROM schema_migrations;
    END IF;

    SELECT count(*) INTO policy_objects
    FROM unnest(ARRAY[
        'external_volume_reference_policies',
        'external_volume_atespace_grants',
        'external_volume_all_atespace_grants',
        'external_volume_atespace_grants_policy_idx'
    ]) AS name
    WHERE to_regclass(target || '.' || name) IS NOT NULL;

    -- Upstream's migration 5 creates three permanent tables and one index.
    policy_intact := (
            SELECT count(*) FROM pg_class
            WHERE oid IN (
                to_regclass(target || '.external_volume_reference_policies'),
                to_regclass(target || '.external_volume_atespace_grants'),
                to_regclass(target || '.external_volume_all_atespace_grants')
            ) AND relkind = 'r' AND relpersistence = 'p'
        ) = 3
        AND EXISTS (
            SELECT 1 FROM pg_index
            WHERE indexrelid = to_regclass(target || '.external_volume_atespace_grants_policy_idx')
              AND indrelid = to_regclass(target || '.external_volume_atespace_grants')
              AND indisvalid AND NOT indisunique
              AND split_part(pg_get_indexdef(indexrelid), ' USING ', 2) = 'btree (volume_atespace, volume_name)'
        );

    intact := EXISTS (
            SELECT 1 FROM pg_class
            WHERE oid = receipts AND relkind = 'r' AND relpersistence = 'p'
        )
        AND (
            SELECT array_agg(attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attnotnull ORDER BY attnum)
            FROM pg_attribute
            WHERE attrelid = receipts AND attnum > 0
        ) = ARRAY[
            'atespace text true',
            'actor_name text true',
            'actor_uid text true',
            'activation_id text true',
            'proto bytea true'
        ]
        AND EXISTS (
            SELECT 1 FROM pg_constraint
            WHERE conrelid = receipts
              AND pg_get_constraintdef(oid) = 'PRIMARY KEY (atespace, actor_name, actor_uid, activation_id)'
        )
        AND EXISTS (
            SELECT 1 FROM pg_proc
            WHERE oid = reject
              AND btrim(regexp_replace(prosrc, '\s+', ' ', 'g'))
                  = 'BEGIN RAISE EXCEPTION ''supervisor termination receipts are immutable''; END;'
        )
        AND EXISTS (
            SELECT 1 FROM pg_trigger
            WHERE tgrelid = receipts AND tgname = 'supervisor_termination_immutable'
              AND tgfoid = reject AND tgenabled = 'O'
              -- No WHEN condition and no column list, which narrow the trigger.
              AND tgqual IS NULL AND cardinality(tgattr::int2[]) = 0
              -- FOR EACH ROW, BEFORE, DELETE and UPDATE
              AND tgtype = 1 + 2 + 8 + 16
        );

    IF (ledger_ok AND CASE
            WHEN top < 5 THEN absent AND policy_objects = 0
            -- Row 5 is the legacy one (no policy objects) or upstream's.
            WHEN top = 5 THEN (intact AND (policy_objects = 0 OR policy_intact)) OR (absent AND policy_intact)
        END) IS NOT TRUE THEN
        RAISE EXCEPTION 'fork migration 900001: unexpected schema state (ledger top %, ledger ok %, receipts intact %, policy objects %, policy intact %)',
            top, ledger_ok, intact, policy_objects, policy_intact;
    END IF;

    IF receipts IS NULL THEN
        -- No actor foreign key: proof survives deletion and later name reuse.
        CREATE TABLE supervisor_terminations (
            atespace TEXT NOT NULL,
            actor_name TEXT NOT NULL,
            actor_uid TEXT NOT NULL,
            activation_id TEXT NOT NULL,
            proto BYTEA NOT NULL,
            PRIMARY KEY (atespace, actor_name, actor_uid, activation_id)
        );

        CREATE FUNCTION reject_supervisor_termination_mutation() RETURNS trigger AS $reject$
        BEGIN
            RAISE EXCEPTION 'supervisor termination receipts are immutable';
        END;
        $reject$ LANGUAGE plpgsql;

        CREATE TRIGGER supervisor_termination_immutable
        BEFORE UPDATE OR DELETE ON supervisor_terminations
        FOR EACH ROW EXECUTE FUNCTION reject_supervisor_termination_mutation();
    ELSIF policy_objects = 0 THEN
        DELETE FROM schema_migrations WHERE version_id = 5;
    END IF;

    -- A row trigger does not fire for TRUNCATE. The legacy objects do not have
    -- this trigger, and a replay finds it.
    DROP TRIGGER IF EXISTS supervisor_termination_no_truncate ON supervisor_terminations;
    CREATE TRIGGER supervisor_termination_no_truncate
    BEFORE TRUNCATE ON supervisor_terminations
    FOR EACH STATEMENT EXECUTE FUNCTION reject_supervisor_termination_mutation();
END;
$migration$;
-- +goose StatementEnd
