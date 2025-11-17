package url

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
)

var ErrTransient = errors.New("transient error, retry")
var ErrDuplicateLongURL = errors.New("long URL already exists")
var ErrShortURLNotFound = errors.New("short URL not found")

type URLStore interface {
	CreateShortURL(string, string, context.Context) error
	GetLongURL(string, context.Context) (string, error)
}

type PostgresURLStore struct {
	db     *sql.DB
	logger *zap.SugaredLogger
}

func NewPostgresURLStore(db *sql.DB, logger *zap.SugaredLogger) *PostgresURLStore {
	return &PostgresURLStore{
		db:     db,
		logger: logger,
	}
}

func (pgs *PostgresURLStore) CreateShortURL(shortURL string, longURL string, ctx context.Context) error {
	query := `
		INSERT INTO urls(short_url, long_url)
		VALUES($1, $2)
	`

	select {
	case <-ctx.Done():
		pgs.logger.Infof("CreateShortURL operation cancelled for %s: %v", shortURL, ctx.Err())
		return ctx.Err()
	default:
	}

	dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	tx, err := pgs.db.BeginTx(dbCtx, nil)
	if err != nil {
		pgs.logger.Errorf("Failed to begin transaction for short URL %s: %v", shortURL, err)
		return ErrTransient
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(dbCtx, query, shortURL, longURL)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
			pgs.logger.Errorf("Attempted to create duplicate long URL: %s", longURL)
			return ErrDuplicateLongURL
		}
		pgs.logger.Errorf("Failed to insert short URL %s: %v", shortURL, err)
		return ErrTransient
	}

	err = tx.Commit()
	if err != nil {
		pgs.logger.Infof("Attempt to commit transaction for short URL %s failed, retrying: %v", shortURL, err)
		return ErrTransient
	}

	pgs.logger.Infow("Successfully created short URL", "shortURL", shortURL, "longURL", longURL)
	return nil
}

func (pgs *PostgresURLStore) GetLongURL(shortURL string, ctx context.Context) (string, error) {
	var longURL string
	query := `
		SELECT long_url from urls
		WHERE short_url = $1
	`

	select {
	case <-ctx.Done():
		pgs.logger.Infof("GetLongURL operation cancelled for %s: %v", shortURL, ctx.Err())
		return "", ctx.Err()
	default:
	}

	dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	err := pgs.db.QueryRowContext(dbCtx, query, shortURL).Scan(&longURL)
	if err != nil {
		if err == sql.ErrNoRows {
			pgs.logger.Errorf("Short URL %s not found in DB, no retry.", shortURL)
			return "", ErrShortURLNotFound
		}
		pgs.logger.Infof("Attempt to get long URL for %s from DB failed, retrying: %v", shortURL, err)
		return "", ErrTransient
	}

	pgs.logger.Infof("Successfully retrieved long URL for %s on attempt.", shortURL)
	return longURL, nil
}