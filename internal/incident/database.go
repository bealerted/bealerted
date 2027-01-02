package incident

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/watch"
)

// queryTimeout is how long an operation on the database may last.
const queryTimeout = 10 * time.Second

// database hides what differs between SQLite, MySQL and PostgreSQL. The queries use ? for their
// values.
type database struct {
	*sql.DB
	kind string
}

// querier is a database or a transaction.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// openDatabase connects, and updates the tables up to a version.
func openDatabase(ctx context.Context, d Database, schema int) (*database, error) {
	db, err := connect(d)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*queryTimeout) // It may have to create the tables.
	defer cancel()
	if err = db.PingContext(ctx); err == nil {
		err = db.migrate(ctx, schema)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("the database cannot be used: %s", watch.OneLine(err.Error()))
	}
	return db, nil
}

// secrets reads the files of the settings.
func (d *Database) secrets() (password string, secure *tls.Config, err error) {
	password = d.Password
	if d.PasswordFile != "" {
		content, err := os.ReadFile(d.PasswordFile)
		if err != nil {
			return "", nil, err
		}
		password = strings.TrimSpace(string(content))
	}
	if d.Secure {
		if secure, err = d.TLS.Load(); err != nil {
			return "", nil, err
		}
		if secure.ServerName == "" {
			secure.ServerName, _, _ = net.SplitHostPort(d.Address)
		}
	}
	return password, secure, nil
}

func connect(d Database) (*database, error) {
	password, secure, err := d.secrets()
	if err != nil {
		return nil, err
	}
	var db *sql.DB
	switch d.Type {
	case "sqlite":
		// Without this file, and modeof for the other ones, everyone could read them.
		file, err := os.OpenFile(d.Path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		// Only this process uses the file: this needs no shared memory, which some systems do not have.
		options := url.Values{"_pragma": {"busy_timeout(3000)", "locking_mode(exclusive)", "journal_mode(wal)", "synchronous(full)", "foreign_keys(on)"}, "_txlock": {"immediate"}, "modeof": {d.Path}}
		if db, err = driver.Open((&url.URL{Scheme: "file", OmitHost: true, Path: d.Path, RawQuery: strings.ReplaceAll(options.Encode(), "+", "%20")}).String()); err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		return &database{db, d.Type}, nil
	case "mysql":
		c := mysql.NewConfig()
		c.Net, c.Addr, c.DBName, c.User, c.Passwd = "tcp", d.Address, d.Name, d.Username, password
		c.TLS, c.Timeout, c.ReadTimeout, c.WriteTimeout = secure, queryTimeout, queryTimeout, queryTimeout
		c.Collation, c.ClientFoundRows, c.Logger = "utf8mb4_bin", true, &mysql.NopLogger{}
		connector, err := mysql.NewConnector(c)
		if err != nil {
			return nil, err
		}
		db = sql.OpenDB(connector)
	case "postgresql":
		address := url.URL{Scheme: "postgres", User: url.UserPassword(d.Username, password), Host: d.Address, Path: "/" + d.Name, RawQuery: "sslmode=disable"}
		c, err := pgx.ParseConfig(address.String())
		if err != nil {
			return nil, errors.New("invalid settings") // The error could have the password.
		}
		c.TLSConfig, c.ConnectTimeout = secure, queryTimeout
		db = stdlib.OpenDB(*c)
	}
	db.SetMaxOpenConns(10)
	db.SetConnMaxLifetime(3 * time.Minute) // A proxy or the server may cut the old ones.
	return &database{db, d.Type}, nil
}

// migrations change the tables from a version to the next one. Never change one that is published.
// The words in braces depend on the database.
var migrations = [][]string{{
	`CREATE TABLE incidents (
		id {id}, title {text} NOT NULL, search_text {text} NOT NULL, level VARCHAR(20) NOT NULL, status VARCHAR(20) NOT NULL,
		created_at BIGINT NOT NULL, created_by {text} NOT NULL, updated_at BIGINT NOT NULL, resolved_at BIGINT NOT NULL
	){options}`,
	`CREATE INDEX incidents_status ON incidents (status)`,
	`CREATE TABLE entries (
		id {id}, incident_id BIGINT NOT NULL, at BIGINT NOT NULL, author {text} NOT NULL, kind VARCHAR(20) NOT NULL, content {text} NOT NULL,
		public SMALLINT NOT NULL, status VARCHAR(20) NOT NULL, edited_at BIGINT NOT NULL,
		FOREIGN KEY (incident_id) REFERENCES incidents (id)
	){options}`,
	`CREATE INDEX entries_incident ON entries (incident_id)`,
	`CREATE TABLE alerts (
		id {id}, incident_id BIGINT NOT NULL, alert_key VARCHAR(64) NOT NULL, name {text} NOT NULL, level VARCHAR(20) NOT NULL,
		labels {text} NOT NULL, annotations {text} NOT NULL, servers {text} NOT NULL, link {text} NOT NULL,
		starts_at BIGINT NOT NULL, ends_at BIGINT NOT NULL,
		UNIQUE (incident_id, alert_key), FOREIGN KEY (incident_id) REFERENCES incidents (id)
	){options}`,
	`CREATE INDEX alerts_ends ON alerts (ends_at)`,
}, {
	`ALTER TABLE incidents ADD COLUMN public_title VARCHAR(200) NOT NULL DEFAULT ''`,
	`CREATE TABLE sends (
		id {id}, entry_id BIGINT NOT NULL, destination VARCHAR(100) NOT NULL, state VARCHAR(20) NOT NULL, error {text} NOT NULL,
		channels {text} NOT NULL, author {text} NOT NULL, at BIGINT NOT NULL,
		UNIQUE (entry_id, destination), FOREIGN KEY (entry_id) REFERENCES entries (id)
	){options}`,
}, {
	`CREATE TABLE maintenances (
		id {id}, token VARCHAR(20) NOT NULL, title {text} NOT NULL, content {text} NOT NULL, matchers {text} NOT NULL,
		starts_at BIGINT NOT NULL, ends_at BIGINT NOT NULL, canceled SMALLINT NOT NULL,
		created_at BIGINT NOT NULL, created_by {text} NOT NULL, updated_at BIGINT NOT NULL, updated_by {text} NOT NULL
	){options}`,
	`CREATE INDEX maintenances_ends ON maintenances (ends_at)`,
	`CREATE TABLE maintenance_silences (
		id {id}, maintenance_id BIGINT NOT NULL, server {text} NOT NULL, state VARCHAR(20) NOT NULL, error {text} NOT NULL,
		silence_end BIGINT NOT NULL, dropped SMALLINT NOT NULL, version BIGINT NOT NULL,
		FOREIGN KEY (maintenance_id) REFERENCES maintenances (id)
	){options}`,
	`CREATE INDEX maintenance_silences_maintenance ON maintenance_silences (maintenance_id)`,
}, {
	`CREATE INDEX alerts_key ON alerts (alert_key)`,
}, {
	`ALTER TABLE maintenances ADD COLUMN public_title VARCHAR(200) NOT NULL DEFAULT ''`,
	`ALTER TABLE maintenances ADD COLUMN public_text {text} NOT NULL{default}`,
}, {
	`CREATE TABLE reviews (
		id {id}, incident_id BIGINT NOT NULL, version BIGINT NOT NULL, summary {text} NOT NULL, cause {text} NOT NULL, next_steps {text} NOT NULL,
		created_at BIGINT NOT NULL, created_by {text} NOT NULL, updated_at BIGINT NOT NULL, updated_by {text} NOT NULL,
		UNIQUE (incident_id), FOREIGN KEY (incident_id) REFERENCES incidents (id)
	){options}`,
}, {
	`CREATE TABLE audit_events (
		id {id}, at BIGINT NOT NULL, account {text} NOT NULL, author {text} NOT NULL, action VARCHAR(50) NOT NULL,
		target {text} NOT NULL, target_id {text} NOT NULL, details {text} NOT NULL, search_text {text} NOT NULL
	){options}`,
	`CREATE INDEX audit_events_at ON audit_events (at)`,
	`CREATE INDEX audit_events_action ON audit_events (action)`,
}, {
	`CREATE TABLE tasks (
		id {id}, incident_id BIGINT NOT NULL, version BIGINT NOT NULL, title {text} NOT NULL, person VARCHAR(100) NOT NULL, due_on VARCHAR(10) NOT NULL,
		state VARCHAR(20) NOT NULL, created_at BIGINT NOT NULL, created_by {text} NOT NULL, updated_at BIGINT NOT NULL, updated_by {text} NOT NULL,
		closed_at BIGINT NOT NULL, FOREIGN KEY (incident_id) REFERENCES incidents (id)
	){options}`,
	`CREATE INDEX tasks_incident ON tasks (incident_id)`,
	`CREATE INDEX tasks_state ON tasks (state, due_on)`,
}, {
	`CREATE TABLE issues (
		id {id}, incident_id BIGINT NOT NULL, tracker VARCHAR(100) NOT NULL, title {text} NOT NULL, content {text} NOT NULL,
		state VARCHAR(20) NOT NULL, error {text} NOT NULL, reference {text} NOT NULL, link {text} NOT NULL,
		author {text} NOT NULL, at BIGINT NOT NULL, FOREIGN KEY (incident_id) REFERENCES incidents (id)
	){options}`,
	`CREATE INDEX issues_incident ON issues (incident_id)`,
}}

// words are what changes between the databases. MySQL 5.7 refuses a default value for a text, and
// gives an empty one to the lines that exist.
var words = map[string]*strings.Replacer{
	"sqlite":     strings.NewReplacer("{id}", "INTEGER PRIMARY KEY AUTOINCREMENT", "{text}", "TEXT", "{default}", " DEFAULT ''", "{options}", ""),
	"mysql":      strings.NewReplacer("{id}", "BIGINT AUTO_INCREMENT PRIMARY KEY", "{text}", "MEDIUMTEXT", "{default}", "", "{options}", " ENGINE=InnoDB CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"),
	"postgresql": strings.NewReplacer("{id}", "BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY", "{text}", "TEXT", "{default}", " DEFAULT ''", "{options}", ""),
}

// migrate creates the tables, or updates them, up to a version.
func (db *database) migrate(ctx context.Context, schema int) error {
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS ba_incident_version (version BIGINT NOT NULL)"); err != nil {
		return err
	}
	return db.transaction(ctx, func(q querier) error {
		var version sql.NullInt64
		if err := q.QueryRowContext(ctx, "SELECT MAX(version) FROM ba_incident_version").Scan(&version); err != nil {
			return err
		}
		if version.Int64 > int64(len(migrations)) {
			return errors.New("a newer version of ba-incident has changed it: use this version, or a backup")
		}
		for i, statements := range migrations[version.Int64:max(int64(schema), version.Int64)] {
			for _, statement := range statements {
				if _, err := q.ExecContext(ctx, words[db.kind].Replace(statement)); err != nil {
					if err := db.alreadyDone(ctx, q, statement, err); err != nil {
						return err
					}
				}
			}
			if _, err := q.ExecContext(ctx, db.query("INSERT INTO ba_incident_version (version) VALUES (?)"), version.Int64+int64(i)+1); err != nil {
				return err
			}
		}
		return nil
	})
}

// alreadyDone returns no error if a statement of a migration failed because an interrupted start had
// done it: MySQL and MariaDB keep each change of the tables at once, even in a transaction.
func (db *database) alreadyDone(ctx context.Context, q querier, statement string, failure error) error {
	const tableExists, columnExists, indexExists = 1050, 1060, 1061
	var refused *mysql.MySQLError
	if db.kind != "mysql" || !errors.As(failure, &refused) {
		return failure
	}
	switch refused.Number {
	case columnExists, indexExists: // The table is ours: it was checked, or an older version has it.
		return nil
	case tableExists:
	default:
		return failure
	}
	// The table of another program must not be used. Ours is still empty: nothing starts before the end.
	name, wanted := tableOf(statement)
	found, err := columnOf(ctx, q, "SELECT column_name FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? ORDER BY ordinal_position", name)
	if err != nil {
		return err
	}
	lines := 0
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+name+" LIMIT 1) AS first_line").Scan(&lines); err != nil { //nolint:gosec // The name is in the migrations.
		return err
	}
	if lines > 0 || !slices.Equal(found, wanted) {
		return fmt.Errorf("the table %s already exists, and is not one that ba-incident has just created: use an empty database", name)
	}
	return nil
}

// tableOf returns the name and the columns of a table that a migration creates.
func tableOf(statement string) (name string, columns []string) {
	head, body, _ := strings.Cut(statement, "(")
	name = strings.Fields(head)[2] // CREATE TABLE name
	depth, start := 0, true
	for _, word := range strings.Fields(strings.NewReplacer("(", " ( ", ")", " ) ", ",", " , ").Replace(body)) {
		switch {
		case word == "(":
			depth++
		case word == ")":
			depth--
		case word == "," && depth == 0:
			start = true
			continue
		case start && depth == 0 && word != "UNIQUE" && word != "FOREIGN":
			columns = append(columns, word)
		}
		start = false
	}
	return name, columns
}

// columnOf returns the only column of a query.
func columnOf(ctx context.Context, q querier, query string, args ...any) (all []string, err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		all = append(all, text)
	}
	return all, rows.Err()
}

// transaction does everything or nothing. The function must only use the querier: SQLite has a
// single connection.
func (db *database) transaction(ctx context.Context, do func(q querier) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // Nothing after a commit.
	if err := do(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return commitError{err}
	}
	return nil
}

// commitError means that nobody knows whether the database has the changes: its answer may be lost.
type commitError struct{ error }

func (e commitError) Unwrap() error { return e.error }

// query writes the values of a query as the database wants them.
func (db *database) query(text string) string {
	if db.kind != "postgresql" {
		return text
	}
	var b strings.Builder
	n := 0
	for _, r := range text {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// insert returns the identifier of the new line.
func (db *database) insert(ctx context.Context, q querier, text string, args ...any) (id int64, err error) {
	if db.kind == "postgresql" {
		err = q.QueryRowContext(ctx, db.query(text+" RETURNING id"), args...).Scan(&id)
		return id, err
	}
	result, err := q.ExecContext(ctx, text, args...)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}
