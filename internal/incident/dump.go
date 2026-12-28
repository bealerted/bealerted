package incident

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// tables are all those with data, each one after those that it refers to.
var tables = []string{"incidents", "entries", "alerts", "sends", "reviews", "tasks", "issues", "audit_events", "maintenances", "maintenance_silences"}

const dumpFormat = "ba-incident"

// A backup is a gzip file of JSON values: a header, then for each table a section followed by its
// lines, and an ending. It is the same for all the databases.
type (
	dumpHeader struct {
		Format string `json:"format"`
		// Schema is the version of the tables.
		Schema  int       `json:"schema"`
		Program string    `json:"program"`
		At      time.Time `json:"at"`
	}
	dumpSection struct {
		Table   string   `json:"table,omitempty"`
		Columns []string `json:"columns,omitempty"`
		// End is in the last value: without it, a part of the file is missing.
		End  bool  `json:"end,omitempty"`
		Rows int64 `json:"rows,omitempty"`
	}
)

// dump writes all the data, as it is at a single moment.
func (db *database) dump(ctx context.Context, to io.Writer, program string, at time.Time) error {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if db.kind == "sqlite" {
		options = nil // Its transactions always see a single moment.
	}
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	compressed, err := gzip.NewWriterLevel(to, gzip.BestSpeed)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(compressed)
	if err := encoder.Encode(dumpHeader{dumpFormat, len(migrations), program, at.UTC()}); err != nil {
		return err
	}
	total := int64(0)
	for _, table := range tables {
		n, err := dumpTable(ctx, tx, encoder, table)
		if err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		total += n
	}
	if err := encoder.Encode(dumpSection{End: true, Rows: total}); err != nil {
		return err
	}
	return compressed.Close()
}

func dumpTable(ctx context.Context, tx *sql.Tx, encoder *json.Encoder, table string) (n int64, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+table+" ORDER BY id") //nolint:gosec // One of the names above.
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return 0, err
	}
	names, values, places := make([]string, len(columns)), make([]any, len(columns)), make([]any, len(columns))
	numbers := make([]bool, len(columns))
	for i, column := range columns {
		names[i], places[i] = column.Name(), &values[i]
		numbers[i] = strings.Contains(column.DatabaseTypeName(), "INT")
	}
	if err := encoder.Encode(dumpSection{Table: table, Columns: names}); err != nil {
		return 0, err
	}
	for ; rows.Next(); n++ {
		if err := rows.Scan(places...); err != nil {
			return n, err
		}
		for i, value := range values {
			text, isText := value.([]byte)
			if !isText {
				continue
			}
			values[i] = string(text)
			if numbers[i] {
				if values[i], err = strconv.ParseInt(string(text), 10, 64); err != nil {
					return n, err
				}
			}
		}
		if err := encoder.Encode(values); err != nil {
			return n, err
		}
	}
	return n, rows.Err()
}

// columnName is what a backup may give to a query.
var columnName = regexp.MustCompile(`^[a-z_]{1,40}$`)

var errTruncated = errors.New("a part of the backup is missing: use another one")

// restore reads a backup into a database without data. It does everything or nothing, except the
// creation of the tables.
func restore(ctx context.Context, d Database, from io.Reader) (header dumpHeader, rows int64, err error) {
	compressed, err := gzip.NewReader(from)
	if err != nil {
		return header, 0, errors.New("this is not a backup of ba-incident")
	}
	decoder := json.NewDecoder(compressed)
	decoder.UseNumber()
	if err := decoder.Decode(&header); err != nil || header.Format != dumpFormat || header.Schema < 1 {
		return header, 0, errors.New("this is not a backup of ba-incident")
	}
	if header.Schema > len(migrations) {
		return header, 0, fmt.Errorf("this backup is from ba-incident %s: use this version, or a newer one", header.Program)
	}
	// The tables are first those of the backup, then they are updated with its data.
	db, err := openDatabase(ctx, d, header.Schema)
	if err != nil {
		return header, 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.checkEmpty(ctx, header.Schema); err != nil {
		return header, 0, err
	}
	err = db.transaction(ctx, func(q querier) error {
		rows, err = db.load(ctx, q, decoder)
		return err
	})
	if err != nil {
		return header, 0, err
	}
	return header, rows, db.migrate(ctx, len(migrations))
}

// checkEmpty refuses to mix a backup with other data.
func (db *database) checkEmpty(ctx context.Context, schema int) error {
	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM ba_incident_version").Scan(&version); err != nil {
		return err
	}
	for _, table := range tables {
		n := 0
		err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n) //nolint:gosec // One of the names above.
		if err == nil && n > 0 {
			return errors.New("the database already has data: a backup is only restored into a new one")
		}
		// Otherwise, the table is newer than the backup.
	}
	if version != schema {
		return errors.New("a newer version of ba-incident has created the tables of the database: restore this backup into a new one")
	}
	return nil
}

func (db *database) load(ctx context.Context, q querier, decoder *json.Decoder) (total int64, err error) {
	table, width, insert := "", 0, ""
	for {
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return 0, errTruncated
		}
		if value[0] != '[' {
			var section dumpSection
			if err := json.Unmarshal(value, &section); err != nil {
				return 0, errors.New("this backup is damaged: use another one")
			}
			if err := db.next(ctx, q, table); err != nil {
				return 0, err
			}
			if section.End {
				// The end of the file has a checksum.
				if err := decoder.Decode(&value); !errors.Is(err, io.EOF) || section.Rows != total {
					return 0, errTruncated
				}
				return total, nil
			}
			table, width = section.Table, len(section.Columns)
			if !slices.Contains(tables, table) || width == 0 || slices.ContainsFunc(section.Columns, func(name string) bool { return !columnName.MatchString(name) }) {
				return 0, errors.New("this backup has an unknown table")
			}
			insert = "INSERT INTO " + table + " (" + strings.Join(section.Columns, ", ") + ")"
			if db.kind == "postgresql" {
				insert += " OVERRIDING SYSTEM VALUE" // For the identifiers.
			}
			insert = db.query(insert + " VALUES (?" + strings.Repeat(", ?", width-1) + ")")
			continue
		}
		line := json.NewDecoder(strings.NewReader(string(value)))
		line.UseNumber()
		var values []any
		if err := line.Decode(&values); err != nil || insert == "" || len(values) != width {
			return 0, errors.New("this backup is damaged: use another one")
		}
		for i := range values {
			if number, ok := values[i].(json.Number); ok {
				if values[i], err = number.Int64(); err != nil {
					return 0, err
				}
			}
		}
		if _, err := q.ExecContext(ctx, insert, values...); err != nil {
			return 0, fmt.Errorf("%s: %w", table, err)
		}
		total++
	}
}

// next makes the identifiers continue after those of a table. Only PostgreSQL does not do it.
func (db *database) next(ctx context.Context, q querier, table string) error {
	if db.kind != "postgresql" || table == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, "SELECT setval(pg_get_serial_sequence('"+table+"', 'id'), MAX(id)) FROM "+table+" HAVING MAX(id) IS NOT NULL") //nolint:gosec // A known name.
	return err
}
