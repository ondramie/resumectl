package main

import (
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

//go:embed migrations/*.sql
var migrations embed.FS

var db *sql.DB

type Job struct {
	ID        int
	UserID    string
	URL       string
	Company   string
	Title     string
	Score     int
	Status    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func InitDB() error {
	dbURL := os.Getenv("NEON_DB_URL")
	if dbURL == "" {
		return fmt.Errorf("NEON_DB_URL not set")
	}

	var err error
	db, err = sql.Open("postgres", dbURL)
	if err != nil {
		return err
	}

	src, err := iofs.New(migrations, "migrations")
	if err != nil {
		return err
	}
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return err
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return err
	}
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return err
	}
	return nil
}

type User struct {
	ID      string
	Email   string
	IsAdmin bool
}

func HashAPIToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func LookupUserByToken(token string) (*User, error) {
	var u User
	err := db.QueryRow(`SELECT id, email, is_admin FROM users WHERE api_token_hash = $1`,
		HashAPIToken(token)).Scan(&u.ID, &u.Email, &u.IsAdmin)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("invalid or unrecognized API token")
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// ensureAdminUser bootstraps a single admin account from the given token
// (RESUMECTL_API_TOKEN), so the token holder never has to go through Google
// sign-in. It also backfills any legacy rows left over from before user_id
// existed. Safe to call repeatedly.
func ensureAdminUser(token string) (*User, error) {
	if token == "" {
		return nil, nil
	}
	if u, err := LookupUserByToken(token); err == nil {
		return u, nil
	}

	email := os.Getenv("RESUMECTL_ADMIN_EMAIL")
	if email == "" {
		email = "admin@resumectl.local"
	}

	id := uuid.NewString()
	_, err := db.Exec(`
		INSERT INTO users (id, email, api_token_hash, is_admin)
		VALUES ($1, $2, $3, true)
		ON CONFLICT (email) DO UPDATE SET api_token_hash = EXCLUDED.api_token_hash, is_admin = true
	`, id, email, HashAPIToken(token))
	if err != nil {
		return nil, err
	}

	u, err := LookupUserByToken(token)
	if err != nil {
		return nil, err
	}

	if _, err := db.Exec(`UPDATE jobs SET user_id = $1 WHERE user_id IS NULL`, u.ID); err != nil {
		return nil, fmt.Errorf("backfilling jobs.user_id: %w", err)
	}
	if _, err := db.Exec(`UPDATE match_runs SET user_id = $1 WHERE user_id IS NULL`, u.ID); err != nil {
		return nil, fmt.Errorf("backfilling match_runs.user_id: %w", err)
	}

	return u, nil
}

// CurrentUser resolves the identity of whoever holds RESUMECTL_API_TOKEN —
// the CLI's caller. Every command that reads/writes jobs must call this.
func CurrentUser() (*User, error) {
	u, err := ensureAdminUser(os.Getenv("RESUMECTL_API_TOKEN"))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, fmt.Errorf("RESUMECTL_API_TOKEN not set — required to identify your account")
	}
	return u, nil
}

func SaveJob(userID, url, company, title string, score int) error {
	_, err := db.Exec(`
		INSERT INTO jobs (url, company, title, score, status, user_id)
		VALUES ($1, $2, $3, $4, 'new', $5)
		ON CONFLICT(url, user_id) DO UPDATE SET
			score = EXCLUDED.score,
			updated_at = NOW()
	`, url, company, title, score, userID)
	return err
}

func SaveMatchRun(userID, jobURL string, score int, strongMatches, gaps []string, sourceHash, tailoredHash, outputDir string) error {
	var jobID int64
	err := db.QueryRow("SELECT id FROM jobs WHERE url = $1 AND user_id = $2", jobURL, userID).Scan(&jobID)
	if err != nil {
		return err
	}

	matchesJSON, _ := json.Marshal(strongMatches)
	gapsJSON, _ := json.Marshal(gaps)

	_, err = db.Exec(`
		INSERT INTO match_runs (job_id, score, strong_matches, gaps, source_resume_hash, tailored_resume_hash, output_dir, user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, jobID, score, string(matchesJSON), string(gapsJSON), sourceHash, tailoredHash, outputDir, userID)
	return err
}

func contentHash(content string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))[:12]
}

func FindJobByQuery(userID, query string) (*Job, error) {
	row := db.QueryRow(`
		SELECT id, url, company, title, score, status, created_at, updated_at
		FROM jobs
		WHERE user_id = $1
			AND (url = $2 OR LOWER(company) LIKE '%' || LOWER($2) || '%' OR LOWER(title) LIKE '%' || LOWER($2) || '%')
		ORDER BY created_at DESC LIMIT 1`, userID, query)
	var j Job
	err := row.Scan(&j.ID, &j.URL, &j.Company, &j.Title, &j.Score, &j.Status, &j.CreatedAt, &j.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("no job found matching %q", query)
	}
	j.UserID = userID
	return &j, err
}

func UpdateJobStatus(userID string, id int, status string) error {
	validStatuses := map[string]bool{"new": true, "applied": true, "screening": true, "interview": true, "offer": true, "rejected": true, "withdrawn": true, "ghosted": true}
	if !validStatuses[status] {
		return fmt.Errorf("invalid status %q: must be one of new, applied, screening, interview, offer, rejected, withdrawn", status)
	}
	var res sql.Result
	var err error
	switch status {
	case "applied":
		res, err = db.Exec(`UPDATE jobs SET status=$1, applied_at=NOW(), updated_at=NOW() WHERE id=$2 AND user_id=$3`, status, id, userID)
	case "rejected":
		res, err = db.Exec(`UPDATE jobs SET status=$1, rejected_at=NOW(), updated_at=NOW() WHERE id=$2 AND user_id=$3`, status, id, userID)
	default:
		res, err = db.Exec(`UPDATE jobs SET status=$1, updated_at=NOW() WHERE id=$2 AND user_id=$3`, status, id, userID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no job with id %d found for this account", id)
	}
	return nil
}

func ListJobs(userID, status string, minScore int) ([]Job, error) {
	query := "SELECT id, url, company, title, score, status, created_at, updated_at FROM jobs WHERE user_id = $1"
	args := []interface{}{userID}
	i := 2

	if status != "" {
		query += fmt.Sprintf(" AND status = $%d", i)
		args = append(args, status)
		i++
	}
	if minScore > 0 {
		query += fmt.Sprintf(" AND score >= $%d", i)
		args = append(args, minScore)
	}
	query += " ORDER BY created_at DESC"

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.URL, &j.Company, &j.Title, &j.Score, &j.Status, &j.CreatedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		j.UserID = userID
		jobs = append(jobs, j)
	}
	return jobs, nil
}
