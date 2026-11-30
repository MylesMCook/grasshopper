package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ClientToken contains metadata only. Raw tokens are never stored in SQLite.
type ClientToken struct {
	ID        int64   `json:"id"`
	Device    string  `json:"device"`
	CreatedAt string  `json:"created_at"`
	RevokedAt *string `json:"revoked_at"`
	// LastSeenAt is when the device last authenticated, to the minute. Nil
	// means it has not connected since activity tracking began.
	LastSeenAt *string `json:"last_seen_at"`
	// Label is the owner's display name for the device. Nil shows the ID.
	Label *string `json:"label"`
	// Review reports the owner's review grant: this active credential may use
	// the owner's memory-view API. Re-pairing starts without it.
	Review bool `json:"review"`
}

// EnsureClientTokenSchema adds the token table in a transaction without
// changing memory tables.
func (w *Writer) EnsureClientTokenSchema(ctx context.Context) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS client_tokens (
		id INTEGER PRIMARY KEY, device TEXT NOT NULL CHECK(length(device) BETWEEN 1 AND 64),
		token_hash BLOB NOT NULL UNIQUE CHECK(length(token_hash)=32),
		created_at TEXT NOT NULL, revoked_at TEXT)`); err != nil {
		return err
	}
	var columns int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('client_tokens')
		WHERE name IN ('id','device','token_hash','created_at','revoked_at')`).Scan(&columns); err != nil || columns != 5 {
		return errors.New("client token schema is incompatible")
	}
	// Activity lives in its own table so older binaries, which check the
	// client_tokens columns exactly, still open a database this one has used.
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS client_token_activity (
		token_id INTEGER PRIMARY KEY REFERENCES client_tokens(id), last_seen_at TEXT NOT NULL)`); err != nil {
		return err
	}
	// Display names are keyed by device ID, so they survive token rotation and
	// never change the ID stored in tokens, scopes or provenance.
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS device_labels (
		device TEXT PRIMARY KEY, label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 64))`); err != nil {
		return err
	}
	// A review grant belongs to one credential, not a device name: revoking it
	// ends the grant, and pairing again under the same name starts without one.
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS client_token_review (
		token_id INTEGER PRIMARY KEY REFERENCES client_tokens(id), granted_at TEXT NOT NULL)`); err != nil {
		return err
	}
	return tx.Commit()
}

// AddClientToken stores a new device token's SHA-256 digest and returns
// metadata only. The caller retains the raw token.
func (w *Writer) AddClientToken(ctx context.Context, device string, hash [sha256.Size]byte) (ClientToken, error) {
	if strings.TrimSpace(device) == "" || len(device) > 64 || strings.IndexFunc(device, unicode.IsControl) >= 0 {
		return ClientToken{}, errors.New("invalid device name")
	}
	created := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := w.db.ExecContext(ctx, `INSERT INTO client_tokens(device,token_hash,created_at) VALUES(?,?,?)`, device, hash[:], created)
	if err != nil {
		return ClientToken{}, err
	}
	id, err := result.LastInsertId()
	return ClientToken{ID: id, Device: device, CreatedAt: created}, err
}

// ClientTokenValid hashes a raw token and reports whether an unrevoked
// matching token exists.
func (r *Reader) ClientTokenValid(ctx context.Context, token string) (bool, error) {
	device, err := r.ClientTokenDevice(ctx, token)
	return device != "", err
}

// ClientTokenDevice returns the registered device for an active credential.
// Empty means no matching active token; neither hashes nor other devices escape.
// A token found active is remembered briefly (see tokenCache), so a database
// kept busy by one client does not delay other clients' authentication.
func (r *Reader) ClientTokenDevice(ctx context.Context, token string) (string, error) {
	hash := sha256.Sum256([]byte(token))
	if entry, ok := r.tokens.get(hash); ok {
		return entry.device, nil
	}
	generation := r.tokens.generation()
	var device string
	err := r.db.QueryRowContext(ctx, `SELECT device FROM client_tokens WHERE token_hash=? AND revoked_at IS NULL`, hash[:]).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if tokenLookupDone != nil {
		tokenLookupDone()
	}
	if err == nil {
		r.tokens.put(hash, cachedToken{device: device}, generation)
	}
	return device, err
}

// ClientTokenReview returns the device for an active credential and whether
// the owner granted it review. An empty device means no active token matched.
// Like ClientTokenDevice, it remembers an active token's answer briefly.
func (r *Reader) ClientTokenReview(ctx context.Context, token string) (string, bool, error) {
	hash := sha256.Sum256([]byte(token))
	if entry, ok := r.tokens.get(hash); ok && entry.reviewKnown {
		return entry.device, entry.review, nil
	}
	generation := r.tokens.generation()
	var device string
	var review bool
	err := r.db.QueryRowContext(ctx, `SELECT t.device, g.token_id IS NOT NULL FROM client_tokens t
		LEFT JOIN client_token_review g ON g.token_id=t.id WHERE t.token_hash=? AND t.revoked_at IS NULL`, hash[:]).Scan(&device, &review)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if tokenLookupDone != nil {
		tokenLookupDone()
	}
	if err == nil {
		r.tokens.put(hash, cachedToken{device: device, review: review, reviewKnown: true}, generation)
	}
	return device, review, err
}

// SetClientTokenReview grants or removes review for an active credential. It
// reports false for an unknown or revoked ID. Repeating either is a no-op.
func (w *Writer) SetClientTokenReview(ctx context.Context, id int64, review bool) (bool, error) {
	// Forget remembered grants once the change has committed or failed, before
	// it returns, so the device's next request sees it.
	defer w.tokens.clear()
	if id <= 0 {
		return false, errors.New("invalid client token ID")
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM client_tokens WHERE id=? AND revoked_at IS NULL)`, id).Scan(&active); err != nil || !active {
		return false, err
	}
	if review {
		_, err = tx.ExecContext(ctx, `INSERT INTO client_token_review(token_id,granted_at) VALUES(?,?) ON CONFLICT(token_id) DO NOTHING`, id, time.Now().UTC().Format(time.RFC3339Nano))
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM client_token_review WHERE token_id=?`, id)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ListClientTokens returns token metadata without hashes or raw tokens.
func (r *Reader) ListClientTokens(ctx context.Context) ([]ClientToken, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT t.id,t.device,t.created_at,t.revoked_at,a.last_seen_at,l.label,
		g.token_id IS NOT NULL AND t.revoked_at IS NULL FROM client_tokens t
		LEFT JOIN client_token_activity a ON a.token_id=t.id LEFT JOIN device_labels l ON l.device=t.device
		LEFT JOIN client_token_review g ON g.token_id=t.id
		ORDER BY t.revoked_at IS NOT NULL, t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []ClientToken{}
	for rows.Next() {
		var item ClientToken
		var revoked, seen, label sql.NullString
		if err := rows.Scan(&item.ID, &item.Device, &item.CreatedAt, &revoked, &seen, &label, &item.Review); err != nil {
			return nil, err
		}
		if revoked.Valid {
			item.RevokedAt = &revoked.String
		}
		if seen.Valid {
			item.LastSeenAt = &seen.String
		}
		if label.Valid {
			item.Label = &label.String
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// RevokeClientToken marks an active token as revoked and removes its review
// grant. It reports false for an unknown or already revoked ID.
func (w *Writer) RevokeClientToken(ctx context.Context, id int64) (bool, error) {
	// Forget remembered tokens once the revoke has committed or failed, before
	// it returns, so the revoked device is refused on its next request.
	defer w.tokens.clear()
	if id <= 0 {
		return false, errors.New("invalid client token ID")
	}
	// The grant goes with the credential in one transaction, so a token row
	// that ever reused this ID could not inherit it.
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE client_tokens SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM client_token_review WHERE token_id=?`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// TouchClientToken records that an active device token authenticated now.
// It writes at most once a minute per token, so frequent requests do not turn
// into frequent database writes.
func (w *Writer) TouchClientToken(ctx context.Context, token string, now time.Time) error {
	hash := sha256.Sum256([]byte(token))
	stamp := now.UTC().Truncate(time.Minute).Format(time.RFC3339)
	_, err := w.db.ExecContext(ctx, `INSERT INTO client_token_activity(token_id,last_seen_at)
		SELECT id,? FROM client_tokens WHERE token_hash=? AND revoked_at IS NULL
		ON CONFLICT(token_id) DO UPDATE SET last_seen_at=excluded.last_seen_at WHERE last_seen_at<>excluded.last_seen_at`, stamp, hash[:])
	return err
}

// SetDeviceLabel names a known device for display. An empty name, or one equal
// to the ID, removes the label so the ID shows again.
func (w *Writer) SetDeviceLabel(ctx context.Context, device, label string) error {
	label = strings.TrimSpace(label)
	if utf8.RuneCountInString(label) > 64 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return errors.New("invalid device name: use up to 64 characters on one line")
	}
	var known bool
	if err := w.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM client_tokens WHERE device=?)`, device).Scan(&known); err != nil {
		return err
	}
	if !known {
		return errors.New("device_not_found")
	}
	if label == "" || label == device {
		_, err := w.db.ExecContext(ctx, `DELETE FROM device_labels WHERE device=?`, device)
		return err
	}
	_, err := w.db.ExecContext(ctx, `INSERT INTO device_labels(device,label) VALUES(?,?) ON CONFLICT(device) DO UPDATE SET label=excluded.label`, device, label)
	return err
}
