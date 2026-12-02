package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
)

// ListProviderConfigs implements catalog.Store.
func (s *Store) ListProviderConfigs(ctx context.Context) ([]*provider.Config, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: begin list providers: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, name, format, base_url, default_model, api_key, disabled, created_at, updated_at
		FROM providers ORDER BY created_at ASC, rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list providers: %w", err)
	}

	configs := make([]*provider.Config, 0)
	for rows.Next() {
		config, err := scanProvider(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("sqlite: scan provider: %w", err)
		}
		configs = append(configs, config)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("sqlite: list providers: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("sqlite: list providers: %w", err)
	}

	// The connection pool has a single connection, so model and header rows are
	// loaded within the same read transaction after the provider cursor closes.
	for _, config := range configs {
		models, err := listProviderModels(ctx, tx, config.ID)
		if err != nil {
			return nil, err
		}
		config.Models = models
		headers, err := listProviderHeaders(ctx, tx, config.ID)
		if err != nil {
			return nil, err
		}
		config.Headers = headers
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: commit list providers: %w", err)
	}
	return configs, nil
}

// GetProviderConfig implements catalog.Store.
func (s *Store) GetProviderConfig(ctx context.Context, id string) (*provider.Config, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("sqlite: begin get provider: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
		SELECT id, name, format, base_url, default_model, api_key, disabled, created_at, updated_at
		FROM providers WHERE id = ?`, id)
	config, err := scanProvider(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, provider.ErrConfigNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get provider: %w", err)
	}
	models, err := listProviderModels(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	config.Models = models
	headers, err := listProviderHeaders(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	config.Headers = headers
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: commit get provider: %w", err)
	}
	return config, nil
}

// CreateProviderConfig implements catalog.Store.
func (s *Store) CreateProviderConfig(ctx context.Context, config *provider.Config) error {
	if config == nil {
		return fmt.Errorf("%w: provider configuration is nil", app.ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin create provider: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO providers (id, name, format, base_url, default_model, api_key, disabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		config.ID, config.Name, string(config.Format), config.BaseURL, config.DefaultModel,
		config.APIKey, boolInt(config.Disabled), formatTime(config.CreatedAt), formatTime(config.UpdatedAt),
	); err != nil {
		return fmt.Errorf("sqlite: create provider: %w", err)
	}
	if err := insertProviderModels(ctx, tx, config); err != nil {
		return err
	}
	if err := insertProviderHeaders(ctx, tx, config); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit create provider: %w", err)
	}
	return nil
}

// UpdateProviderConfig implements catalog.Store.
func (s *Store) UpdateProviderConfig(ctx context.Context, config *provider.Config) error {
	if config == nil {
		return fmt.Errorf("%w: provider configuration is nil", app.ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin update provider: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if config.Disabled {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM threads WHERE provider = ?`, config.ID).Scan(&count); err != nil {
			return fmt.Errorf("sqlite: count provider threads: %w", err)
		}
		if count > 0 {
			return fmt.Errorf("%w: %d thread(s) still use it", provider.ErrConfigInUse, count)
		}
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE providers
		SET name = ?, format = ?, base_url = ?, default_model = ?, api_key = ?, disabled = ?, updated_at = ?
		WHERE id = ?`,
		config.Name, string(config.Format), config.BaseURL, config.DefaultModel,
		config.APIKey, boolInt(config.Disabled), formatTime(config.UpdatedAt), config.ID,
	)
	if err != nil {
		return fmt.Errorf("sqlite: update provider: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: update provider: %w", err)
	}
	if affected == 0 {
		return provider.ErrConfigNotFound
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM provider_models WHERE provider_id = ?`, config.ID); err != nil {
		return fmt.Errorf("sqlite: replace provider models: %w", err)
	}
	if err := insertProviderModels(ctx, tx, config); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM provider_headers WHERE provider_id = ?`, config.ID); err != nil {
		return fmt.Errorf("sqlite: replace provider headers: %w", err)
	}
	if err := insertProviderHeaders(ctx, tx, config); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit update provider: %w", err)
	}
	return nil
}

// DeleteProviderConfig implements catalog.Store. The thread-reference check and
// delete share one transaction so a concurrent thread cannot start using a
// provider while it is being removed.
func (s *Store) DeleteProviderConfig(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin delete provider: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM threads WHERE provider = ?`, id).Scan(&count); err != nil {
		return fmt.Errorf("sqlite: count provider threads: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("%w: %d thread(s) still use it", provider.ErrConfigInUse, count)
	}

	result, err := tx.ExecContext(ctx, `DELETE FROM providers WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete provider: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: delete provider: %w", err)
	}
	if affected == 0 {
		return provider.ErrConfigNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit delete provider: %w", err)
	}
	return nil
}

// CountThreadsByProvider counts threads pinned to one provider. It is used to
// preserve the legacy Google provider on upgrade.
func (s *Store) CountThreadsByProvider(ctx context.Context, providerID string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM threads WHERE provider = ?`, providerID).Scan(&count); err != nil {
		return 0, fmt.Errorf("sqlite: count provider threads: %w", err)
	}
	return count, nil
}

// DataVersion returns SQLite's PRAGMA data_version for this connection, which
// increments whenever another connection commits a write to the database file.
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	var version int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("sqlite: read data_version: %w", err)
	}
	return version, nil
}

func listProviderModels(ctx context.Context, tx *sql.Tx, providerID string) ([]provider.ModelInfo, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT model_id, name, reasoning_levels FROM provider_models
		WHERE provider_id = ? ORDER BY position ASC`, providerID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list provider models: %w", err)
	}
	defer func() { _ = rows.Close() }()

	models := make([]provider.ModelInfo, 0)
	for rows.Next() {
		var (
			model        provider.ModelInfo
			reasoningRaw string
		)
		if err := rows.Scan(&model.ID, &model.Name, &reasoningRaw); err != nil {
			return nil, fmt.Errorf("sqlite: scan provider model: %w", err)
		}
		if strings.TrimSpace(reasoningRaw) != "" {
			var levels []string
			if err := json.Unmarshal([]byte(reasoningRaw), &levels); err != nil {
				return nil, fmt.Errorf("sqlite: decode model %q reasoning_levels: %w", model.ID, err)
			}
			model.ReasoningLevels = levels
		}
		models = append(models, model)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list provider models: %w", err)
	}
	return models, nil
}

func insertProviderModels(ctx context.Context, tx *sql.Tx, config *provider.Config) error {
	for position, model := range config.Models {
		reasoningJSON := ""
		if len(model.ReasoningLevels) > 0 {
			encoded, err := json.Marshal(model.ReasoningLevels)
			if err != nil {
				return fmt.Errorf("sqlite: encode model %q reasoning_levels: %w", model.ID, err)
			}
			reasoningJSON = string(encoded)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO provider_models (provider_id, position, model_id, name, reasoning_levels)
			VALUES (?, ?, ?, ?, ?)`,
			config.ID, position, model.ID, model.Name, reasoningJSON,
		); err != nil {
			return fmt.Errorf("sqlite: create provider model: %w", err)
		}
	}
	return nil
}

func listProviderHeaders(ctx context.Context, tx *sql.Tx, providerID string) ([]provider.Header, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT name, value, dynamic, secret FROM provider_headers
		WHERE provider_id = ? ORDER BY position ASC`, providerID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list provider headers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	headers := make([]provider.Header, 0)
	for rows.Next() {
		var (
			header  provider.Header
			dynamic int
			secret  int
		)
		if err := rows.Scan(&header.Name, &header.Value, &dynamic, &secret); err != nil {
			return nil, fmt.Errorf("sqlite: scan provider header: %w", err)
		}
		header.Dynamic = dynamic != 0
		header.Secret = secret != 0
		headers = append(headers, header)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list provider headers: %w", err)
	}
	return headers, nil
}

func insertProviderHeaders(ctx context.Context, tx *sql.Tx, config *provider.Config) error {
	for position, header := range config.Headers {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO provider_headers (provider_id, position, name, value, dynamic, secret)
			VALUES (?, ?, ?, ?, ?, ?)`,
			config.ID, position, header.Name, header.Value, boolInt(header.Dynamic), boolInt(header.Secret),
		); err != nil {
			return fmt.Errorf("sqlite: create provider header: %w", err)
		}
	}
	return nil
}

func scanProvider(row scanner) (*provider.Config, error) {
	var (
		config    provider.Config
		format    string
		disabled  int
		createdAt string
		updatedAt string
	)
	if err := row.Scan(
		&config.ID, &config.Name, &format, &config.BaseURL, &config.DefaultModel,
		&config.APIKey, &disabled, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	config.Format = provider.Format(format)
	config.Disabled = disabled != 0
	config.CreatedAt = parseTime(createdAt)
	config.UpdatedAt = parseTime(updatedAt)
	return &config, nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
