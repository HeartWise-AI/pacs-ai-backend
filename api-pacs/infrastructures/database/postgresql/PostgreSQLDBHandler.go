package postgresql

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"api-pacs/infrastructures/database/postgresql/types"
)

// PostgreSQLDBHandler handles postgresql operations
type PostgreSQLDBHandler struct {
	Conn *sqlx.DB
}

// Begin starts a new transaction
func (h *PostgreSQLDBHandler) Begin() (*sqlx.Tx, error) {
	tx, err := h.Conn.Beginx()
	if err != nil {
		return nil, err
	}

	return tx, nil
}

// bundledDatabaseHost is the compose service of the bundled control-plane
// Postgres. It is reached over the local pacs-net Docker network and serves no TLS.
const bundledDatabaseHost = "postgresql"

// Connect opens a new connection to the postgresql interface
func (h *PostgreSQLDBHandler) Connect(params types.ConnectionParams) error {
	config, err := pgx.ParseConfig(connectionURL(params))
	if err != nil {
		return fmt.Errorf("[SERVER] Failed to parse database config: %w", err)
	}
	config.RuntimeParams["timezone"] = configuredTimezone()

	db := sqlx.NewDb(stdlib.OpenDB(*config), "pgx")

	db.SetConnMaxLifetime(time.Minute * 4)
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)

	err = db.Ping()
	if err != nil {
		return fmt.Errorf("[SERVER] Error connecting to the database! %w", err)
	}

	h.Conn = db

	fmt.Println("[SERVER] Database connected successfully")

	return nil
}

// connectionURL requires certificate-verified TLS for every host except a
// loopback or bundled database. POSTGRES_SSLROOTCERT names the CA bundle that
// signs the server certificate; without it the system roots are used.
func connectionURL(params types.ConnectionParams) string {
	query := url.Values{}
	if isLocalDatabaseHost(params.DBHost) {
		query.Set("sslmode", "disable")
	} else {
		query.Set("sslmode", "verify-full")
		if rootCert := os.Getenv("POSTGRES_SSLROOTCERT"); rootCert != "" {
			query.Set("sslrootcert", rootCert)
		}
	}

	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(params.DBUsername, params.DBPassword),
		Host:     net.JoinHostPort(params.DBHost, params.DBPort),
		Path:     "/" + params.DBDatabase,
		RawQuery: query.Encode(),
	}

	return u.String()
}

func isLocalDatabaseHost(host string) bool {
	if host == "localhost" || host == bundledDatabaseHost {
		return true
	}
	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func configuredTimezone() string {
	value := os.Getenv("APP_TIMEZONE")
	if value == "" {
		return "America/Toronto"
	}

	return value
}

// Execute executes the postgresql statement following NamedExec
// It requires a valid sql statement and its struct
func (h *PostgreSQLDBHandler) Execute(stmt string, model interface{}) (sql.Result, error) {
	res, err := h.Conn.NamedExec(stmt, model)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// Query selects rows given by the sql statement
// It requires the statement, the model to bind the statement, and the target bind model for the results
func (h *PostgreSQLDBHandler) Query(qstmt string, model interface{}, bindModel interface{}) error {
	nstmt, err := h.Conn.PrepareNamed(qstmt)
	if err != nil {
		return err
	}
	defer nstmt.Close()

	return nstmt.Select(bindModel, model)
}

// QueryRow selects a row given by the sql statement
// It requires the statement, the model to bind the statement, and the target bind model for the result
func (h *PostgreSQLDBHandler) QueryRow(qstmt string, model interface{}, bindModel interface{}) error {
	nstmt, err := h.Conn.PrepareNamed(qstmt)
	if err != nil {
		return err
	}
	defer nstmt.Close()

	return nstmt.Get(bindModel, model)
}
