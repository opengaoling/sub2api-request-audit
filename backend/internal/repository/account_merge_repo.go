package repository

import (
	"context"
	"errors"
	"fmt"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ListAllForMerge loads all OAuth accounts eligible for automatic deduplication
// across every status (active, inactive, error).
func (r *accountRepository) ListAllForMerge(ctx context.Context) ([]service.Account, error) {
	accounts, err := r.client.Account.Query().
		Where(
			dbaccount.PlatformIn(service.PlatformOpenAI, service.PlatformAnthropic),
			dbaccount.TypeEQ(service.AccountTypeOAuth),
		).
		Order(dbent.Asc(dbaccount.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return r.accountsToService(ctx, accounts)
}

// MergeDuplicateAccounts atomically reassigns historical usage logs and group
// memberships from loserIDs to keeperID, updates keeperID with the winning
// token bundle and merged metadata, and deletes the duplicate loser rows.
func (r *accountRepository) MergeDuplicateAccounts(ctx context.Context, keeperID int64, loserIDs []int64, merged *service.Account) error {
	if keeperID <= 0 || len(loserIDs) == 0 || merged == nil {
		return nil
	}

	tx, err := r.client.Tx(ctx)
	if err != nil && !errors.Is(err, dbent.ErrTxStarted) {
		return err
	}

	var txClient *dbent.Client
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		txClient = tx.Client()
	} else {
		txClient = r.client
	}

	var hasSoraTable bool
	if rows, qErr := txClient.QueryContext(ctx, "SELECT to_regclass('public.sora_accounts') IS NOT NULL"); qErr == nil {
		if rows.Next() {
			_ = rows.Scan(&hasSoraTable)
		}
		_ = rows.Close()
	}

	for _, loserID := range loserIDs {
		if loserID <= 0 || loserID == keeperID {
			continue
		}
		// Preserve all historical usage logs on the keeper account instead of cascading delete.
		if _, err := txClient.ExecContext(ctx, "UPDATE usage_logs SET account_id = $1 WHERE account_id = $2", keeperID, loserID); err != nil {
			return fmt.Errorf("reassign usage_logs from %d to %d: %w", loserID, keeperID, err)
		}
		// Union group memberships.
		if _, err := txClient.ExecContext(
			ctx,
			`INSERT INTO account_groups (account_id, group_id, priority, created_at)
			 SELECT $1, group_id, priority, created_at FROM account_groups WHERE account_id = $2
			 ON CONFLICT (account_id, group_id) DO NOTHING`,
			keeperID,
			loserID,
		); err != nil {
			return fmt.Errorf("merge account_groups from %d to %d: %w", loserID, keeperID, err)
		}
		if _, err := txClient.ExecContext(ctx, "DELETE FROM account_groups WHERE account_id = $1", loserID); err != nil {
			return fmt.Errorf("delete loser account_groups %d: %w", loserID, err)
		}
		if _, err := txClient.ExecContext(ctx, "DELETE FROM scheduled_test_plans WHERE account_id = $1", loserID); err != nil {
			return fmt.Errorf("delete loser scheduled_test_plans %d: %w", loserID, err)
		}
		// Release loser's unique openai_fingerprint_id before updating keeperID in case
		// keeper adopts it (avoids accounts_openai_oauth_fingerprint_unique_idx conflict).
		if _, err := txClient.ExecContext(ctx, "UPDATE accounts SET extra = extra - 'openai_fingerprint_id' WHERE id = $1 AND extra ? 'openai_fingerprint_id'", loserID); err != nil {
			return fmt.Errorf("clear loser fingerprint %d: %w", loserID, err)
		}
		if hasSoraTable {
			if _, err := txClient.ExecContext(
				ctx,
				`DELETE FROM sora_accounts
				 WHERE account_id = $2
				   AND EXISTS (SELECT 1 FROM sora_accounts WHERE account_id = $1)`,
				keeperID,
				loserID,
			); err != nil {
				return fmt.Errorf("dedupe sora_accounts %d: %w", loserID, err)
			}
			if _, err := txClient.ExecContext(ctx, "UPDATE sora_accounts SET account_id = $1 WHERE account_id = $2", keeperID, loserID); err != nil {
				return fmt.Errorf("reassign sora_accounts from %d to %d: %w", loserID, keeperID, err)
			}
		}
	}

	upd := txClient.Account.UpdateOneID(keeperID).
		SetCredentials(merged.Credentials).
		SetExtra(merged.Extra).
		SetStatus(merged.Status).
		SetSchedulable(merged.Schedulable).
		SetErrorMessage(merged.ErrorMessage).
		SetTempUnschedulableReason(merged.TempUnschedulableReason)

	if merged.ProxyID != nil {
		upd.SetNillableProxyID(merged.ProxyID)
	}
	if merged.Notes != nil {
		upd.SetNillableNotes(merged.Notes)
	}
	if merged.RateLimitedAt != nil {
		upd.SetRateLimitedAt(*merged.RateLimitedAt)
	} else {
		upd.ClearRateLimitedAt()
	}
	if merged.RateLimitResetAt != nil {
		upd.SetRateLimitResetAt(*merged.RateLimitResetAt)
	} else {
		upd.ClearRateLimitResetAt()
	}
	if merged.OverloadUntil != nil {
		upd.SetOverloadUntil(*merged.OverloadUntil)
	} else {
		upd.ClearOverloadUntil()
	}
	if merged.TempUnschedulableUntil != nil {
		upd.SetTempUnschedulableUntil(*merged.TempUnschedulableUntil)
	} else {
		upd.ClearTempUnschedulableUntil()
	}

	if err := upd.Exec(ctx); err != nil {
		return fmt.Errorf("update keeper account %d: %w", keeperID, err)
	}

	if _, err := txClient.Account.Delete().Where(dbaccount.IDIn(loserIDs...)).Exec(ctx); err != nil {
		return fmt.Errorf("delete duplicate accounts %v: %w", loserIDs, err)
	}

	if tx != nil {
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	for _, loserID := range loserIDs {
		id := loserID
		r.deleteSchedulerAccountSnapshot(ctx, id)
		if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue duplicate account delete failed: account=%d err=%v", id, err)
		}
	}
	r.syncSchedulerAccountSnapshot(ctx, keeperID)
	if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &keeperID, nil, buildSchedulerGroupPayload(merged.GroupIDs)); err != nil {
		logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue merged account update failed: account=%d err=%v", keeperID, err)
	}
	return nil
}
