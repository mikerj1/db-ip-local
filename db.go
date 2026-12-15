package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

const (
	schemaLive    = "dbip"
	schemaStaging = "dbip_staging"
	schemaOld     = "dbip_old"
)

func connect(ctx context.Context, cfg config, database string) (*pgx.Conn, error) {
	pc, err := pgx.ParseConfig("")
	if err != nil {
		return nil, err
	}
	pc.Host, pc.Port, pc.User, pc.Password, pc.Database = cfg.Host, cfg.Port, cfg.User, cfg.Password, database
	pc.RuntimeParams["application_name"] = "dbip-refresh"
	conn, err := pgx.ConnectConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s@%s:%d/%s: %w", cfg.User, cfg.Host, cfg.Port, database, err)
	}
	return conn, nil
}

// ensureDatabase creates the target database (owned by the writer) if missing.
func ensureDatabase(ctx context.Context, cfg config) error {
	conn, err := connect(ctx, cfg, "postgres")
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, cfg.Database).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	log.Printf("creating database %s", cfg.Database)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{cfg.Database}.Sanitize())
	return err
}

func ensureLogTable(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS public.dbip_refresh_log (
    id               bigserial PRIMARY KEY,
    loaded_at        timestamptz NOT NULL DEFAULT now(),
    release_name     text NOT NULL,
    release_date     text,
    sha1             text,
    md5              text,
    networks         bigint NOT NULL,
    locations        bigint NOT NULL,
    duration_seconds integer NOT NULL
)`)
	return err
}

// lastLoaded returns the sha1 of the release currently live ("" if none or
// if it came from a local file).
func lastLoaded(ctx context.Context, conn *pgx.Conn) (string, error) {
	var live bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schemaLive).Scan(&live); err != nil || !live {
		return "", err
	}
	var sha1 string
	err := conn.QueryRow(ctx, `SELECT coalesce(sha1, '') FROM public.dbip_refresh_log ORDER BY id DESC LIMIT 1`).Scan(&sha1)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return sha1, err
}

type loadStats struct {
	Networks, Locations, IPv4, IPv6 int64
}

const stagingDDL = `
DROP SCHEMA IF EXISTS dbip_staging CASCADE;
CREATE SCHEMA dbip_staging;

-- One row per distinct MMDB data record (many networks share a record).
CREATE TABLE dbip_staging.location (
    id                    integer NOT NULL,
    continent_code        text,
    continent_name        text,
    country_code          text,
    country_name          text,
    country_geoname_id    bigint,
    is_in_european_union  boolean,
    stateprov_code        text,
    stateprov             text,
    district              text,
    city                  text,
    city_geoname_id       bigint,
    postal_code           text,
    latitude              double precision,
    longitude             double precision,
    time_zone             text,
    weather_code          text,
    isp                   text,
    organization          text,
    asn                   bigint,
    as_organization       text,
    connection_type       text,
    user_type             text,
    is_anycast            boolean,
    raw                   jsonb NOT NULL  -- full record, English names only
);

CREATE TABLE dbip_staging.network (
    network      cidr    NOT NULL,
    location_id  integer NOT NULL
);
`

type netRow struct {
	prefix netip.Prefix
	locID  int32
}

// loadMMDB streams every network in the MMDB into dbip_staging, deduplicating
// location records by their offset in the MMDB data section.
func loadMMDB(ctx context.Context, cfg config, conn *pgx.Conn, path string) (loadStats, error) {
	var st loadStats
	db, err := maxminddb.Open(path)
	if err != nil {
		return st, fmt.Errorf("opening %s: %w", path, err)
	}
	defer db.Close()
	log.Printf("MMDB %s, built %s, IPv%d", db.Metadata.DatabaseType, db.Metadata.BuildTime().Format(time.DateOnly), db.Metadata.IPVersion)

	if _, err := conn.Exec(ctx, stagingDDL); err != nil {
		return st, fmt.Errorf("creating staging schema: %w", err)
	}

	locConn, err := connect(ctx, cfg, cfg.Database)
	if err != nil {
		return st, err
	}
	defer locConn.Close(ctx)
	netConn, err := connect(ctx, cfg, cfg.Database)
	if err != nil {
		return st, err
	}
	defer netConn.Close(ctx)
	for _, c := range []*pgx.Conn{locConn, netConn} {
		if _, err := c.Exec(ctx, `SET synchronous_commit = off`); err != nil {
			return st, err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	locCh := make(chan []any, 1024)
	netCh := make(chan netRow, 65536)
	errCh := make(chan error, 3)

	// Producer: walk the tree.
	go func() {
		defer close(locCh)
		defer close(netCh)
		seen := make(map[uintptr]int32, 1<<20)
		started := time.Now()
		for res := range db.Networks() {
			if err := res.Err(); err != nil {
				errCh <- fmt.Errorf("reading MMDB: %w", err)
				return
			}
			off := res.Offset()
			id, ok := seen[off]
			if !ok {
				var rec map[string]any
				if err := res.Decode(&rec); err != nil {
					errCh <- fmt.Errorf("decoding record at offset %d: %w", off, err)
					return
				}
				id = int32(len(seen) + 1)
				seen[off] = id
				row, err := locationRow(id, rec)
				if err != nil {
					errCh <- err
					return
				}
				select {
				case locCh <- row:
				case <-ctx.Done():
					return
				}
			}
			p := normalizePrefix(res.Prefix())
			if p.Addr().Is4() {
				st.IPv4++
			} else {
				st.IPv6++
			}
			select {
			case netCh <- netRow{p, id}:
			case <-ctx.Done():
				return
			}
			if n := st.IPv4 + st.IPv6; n%2_000_000 == 0 {
				log.Printf("load: %dM networks, %d locations (%.0f/s)", n/1_000_000, len(seen), float64(n)/time.Since(started).Seconds())
			}
		}
		st.Locations = int64(len(seen))
		errCh <- nil
	}()

	locCols := []string{"id", "continent_code", "continent_name", "country_code", "country_name", "country_geoname_id",
		"is_in_european_union", "stateprov_code", "stateprov", "district", "city", "city_geoname_id", "postal_code",
		"latitude", "longitude", "time_zone", "weather_code", "isp", "organization", "asn", "as_organization",
		"connection_type", "user_type", "is_anycast", "raw"}
	go func() {
		_, err := locConn.CopyFrom(ctx, pgx.Identifier{schemaStaging, "location"}, locCols,
			pgx.CopyFromFunc(func() ([]any, error) {
				row, ok := <-locCh
				if !ok {
					return nil, nil
				}
				return row, nil
			}))
		if err != nil {
			err = fmt.Errorf("COPY location: %w", err)
		}
		errCh <- err
	}()
	go func() {
		row := make([]any, 2)
		n, err := netConn.CopyFrom(ctx, pgx.Identifier{schemaStaging, "network"}, []string{"network", "location_id"},
			pgx.CopyFromFunc(func() ([]any, error) {
				r, ok := <-netCh
				if !ok {
					return nil, nil
				}
				row[0], row[1] = r.prefix, r.locID
				return row, nil
			}))
		if err != nil {
			err = fmt.Errorf("COPY network: %w", err)
		}
		st.Networks = n
		errCh <- err
	}()

	var firstErr error
	for range 3 {
		if err := <-errCh; err != nil && firstErr == nil {
			firstErr = err
			cancel()
			// Unblock COPY readers waiting on channels that may never close.
			go func() {
				for range locCh {
				}
			}()
			go func() {
				for range netCh {
				}
			}()
		}
	}
	if firstErr != nil {
		return st, firstErr
	}
	log.Printf("copied %d networks (%d IPv4, %d IPv6) and %d location records", st.Networks, st.IPv4, st.IPv6, st.Locations)

	log.Printf("building indexes, view and lookup function (this takes a while)")
	t := time.Now()
	if _, err := conn.Exec(ctx, `SET maintenance_work_mem = '2GB'`); err != nil {
		return st, err
	}
	return st, postLoad(ctx, conn, t)
}

// postLoad adds keys/indexes, the lookup view and function, and stats.
func postLoad(ctx context.Context, conn *pgx.Conn, started time.Time) error {
	stmts := []string{
		`ALTER TABLE dbip_staging.location ADD PRIMARY KEY (id)`,
		// SP-GiST: ~1000x fewer page reads than GiST for network >>= ip lookups.
		`CREATE INDEX network_spgist ON dbip_staging.network USING spgist (network inet_ops)`,
		`ALTER TABLE dbip_staging.network ADD CONSTRAINT network_location_fk FOREIGN KEY (location_id) REFERENCES dbip_staging.location (id) NOT VALID`,
		`CREATE VIEW dbip_staging.lookup_v AS
    SELECT n.network, l.*
    FROM dbip_staging.network n
    JOIN dbip_staging.location l ON l.id = n.location_id`,
		`CREATE FUNCTION dbip_staging.lookup(ip inet) RETURNS SETOF dbip_staging.lookup_v
LANGUAGE sql STABLE PARALLEL SAFE
BEGIN ATOMIC
    SELECT * FROM dbip_staging.lookup_v v WHERE v.network >>= ip LIMIT 1;
END`,
		`ANALYZE dbip_staging.location`,
		`ANALYZE dbip_staging.network`,
	}
	for _, s := range stmts {
		t := time.Now()
		if _, err := conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("%.60s...: %w", s, err)
		}
		log.Printf("  %.50s… %s", firstLine(s), time.Since(t).Round(time.Second))
	}
	log.Printf("post-load done in %s", time.Since(started).Round(time.Second))
	return nil
}

func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' {
			return s[:i]
		}
	}
	return s
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
		p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
	}
	return p.Masked()
}

func swapIn(ctx context.Context, conn *pgx.Conn, keepPrevious bool) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var hasLive bool
	stmts := []string{`SET LOCAL lock_timeout = '60s'`, `DROP SCHEMA IF EXISTS dbip_old CASCADE`}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schemaLive).Scan(&hasLive); err != nil {
		return err
	}
	if hasLive {
		stmts = append(stmts, `ALTER SCHEMA dbip RENAME TO dbip_old`)
	}
	stmts = append(stmts, `ALTER SCHEMA dbip_staging RENAME TO dbip`)
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("swap (%s): %w", s, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("swapped new copy into schema %s", schemaLive)
	if hasLive && !keepPrevious {
		if _, err := conn.Exec(ctx, `DROP SCHEMA dbip_old CASCADE`); err != nil {
			return fmt.Errorf("dropping previous copy: %w", err)
		}
	}
	return nil
}

// applyAndVerifyGrants gives the reader role read access to everything in the
// schema plus the refresh log, then checks the privileges actually took.
func applyAndVerifyGrants(ctx context.Context, conn *pgx.Conn, cfg config, schema string) error {
	role := cfg.ReaderRole
	var roleOK, schemaOK bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1),
	                                     EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $2)`, role, schema).Scan(&roleOK, &schemaOK); err != nil {
		return err
	}
	if !roleOK {
		return fmt.Errorf("reader role %q does not exist", role)
	}
	if !schemaOK {
		return fmt.Errorf("schema %s does not exist yet; run a full refresh first", schema)
	}
	r, s, d := pgx.Identifier{role}.Sanitize(), pgx.Identifier{schema}.Sanitize(), pgx.Identifier{cfg.Database}.Sanitize()
	for _, stmt := range []string{
		"GRANT CONNECT ON DATABASE " + d + " TO " + r,
		"GRANT USAGE ON SCHEMA " + s + " TO " + r,
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + s + " TO " + r,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA " + s + " TO " + r,
		"GRANT USAGE ON SCHEMA public TO " + r,
		"GRANT SELECT ON public.dbip_refresh_log TO " + r,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}

	var missing []string
	rows, err := conn.Query(ctx, `
SELECT 'CONNECT on database ' || current_database() FROM (SELECT 1) x WHERE NOT has_database_privilege($1, current_database(), 'CONNECT')
UNION ALL SELECT 'USAGE on schema ' || $2 WHERE NOT has_schema_privilege($1, $2, 'USAGE')
UNION ALL SELECT 'SELECT on ' || c.oid::regclass FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
          WHERE n.nspname = $2 AND c.relkind IN ('r','v','m') AND NOT has_table_privilege($1, c.oid, 'SELECT')
UNION ALL SELECT 'EXECUTE on ' || p.oid::regprocedure FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
          WHERE n.nspname = $2 AND NOT has_function_privilege($1, p.oid, 'EXECUTE')
UNION ALL SELECT 'SELECT on public.dbip_refresh_log' WHERE NOT has_table_privilege($1, 'public.dbip_refresh_log', 'SELECT')`, role, schema)
	if err != nil {
		return err
	}
	missing, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("reader role %s is still missing: %v", role, missing)
	}
	log.Printf("verified %s can read schema %s", role, schema)
	return nil
}

func recordRefresh(ctx context.Context, conn *pgx.Conn, rel release, st loadStats, dur time.Duration) error {
	_, err := conn.Exec(ctx, `
INSERT INTO public.dbip_refresh_log (release_name, release_date, sha1, md5, networks, locations, duration_seconds)
VALUES ($1, $2, nullif($3, ''), nullif($4, ''), $5, $6, $7)`,
		rel.Name, rel.Date, rel.SHA1, rel.MD5, st.Networks, st.Locations, int(dur.Seconds()))
	return err
}

func smokeTest(ctx context.Context, conn *pgx.Conn) error {
	for _, ip := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		var network, country, city, isp, org *string
		var asn *int64
		err := conn.QueryRow(ctx, `SELECT network::text, country_code, city, isp, organization, asn FROM dbip.lookup($1::inet)`, ip).
			Scan(&network, &country, &city, &isp, &org, &asn)
		if errors.Is(err, pgx.ErrNoRows) {
			log.Printf("lookup %s: no match", ip)
			continue
		}
		if err != nil {
			return fmt.Errorf("smoke-test lookup %s: %w", ip, err)
		}
		log.Printf("lookup %s → %s %s / %s / isp=%s org=%s asn=%s", ip, s(network), s(country), s(city), s(isp), s(org), i(asn))
	}
	return nil
}

func s(p *string) string {
	if p == nil {
		return "∅"
	}
	return *p
}

func i(p *int64) string {
	if p == nil {
		return "∅"
	}
	return fmt.Sprint(*p)
}

// --- record flattening ------------------------------------------------------

func locationRow(id int32, rec map[string]any) ([]any, error) {
	raw, err := json.Marshal(englishOnly(rec))
	if err != nil {
		return nil, fmt.Errorf("encoding record %d as JSON: %w", id, err)
	}
	return []any{
		id,
		str(rec, "continent", "code"),
		str(rec, "continent", "names", "en"),
		str(rec, "country", "iso_code"),
		str(rec, "country", "names", "en"),
		num(rec, "country", "geoname_id"),
		boolean(rec, "country", "is_in_european_union"),
		str(rec, "subdivisions", 0, "iso_code"),
		str(rec, "subdivisions", 0, "names", "en"),
		str(rec, "subdivisions", 1, "names", "en"),
		str(rec, "city", "names", "en"),
		num(rec, "city", "geoname_id"),
		str(rec, "postal", "code"),
		float(rec, "location", "latitude"),
		float(rec, "location", "longitude"),
		str(rec, "location", "time_zone"),
		str(rec, "location", "weather_code"),
		str(rec, "traits", "isp"),
		str(rec, "traits", "organization"),
		num(rec, "traits", "autonomous_system_number"),
		str(rec, "traits", "autonomous_system_organization"),
		str(rec, "traits", "connection_type"),
		str(rec, "traits", "user_type"),
		boolean(rec, "traits", "is_anycast"),
		json.RawMessage(raw),
	}, nil
}

// englishOnly drops every non-English entry from "names" maps (the MMDB
// carries 10 languages), which cuts the raw column by roughly two thirds.
func englishOnly(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if names, ok := val.(map[string]any); ok && k == "names" {
				en := map[string]any{}
				if s, ok := names["en"]; ok {
					en["en"] = s
				}
				t[k] = en
			} else {
				t[k] = englishOnly(val)
			}
		}
	case []any:
		for i := range t {
			t[i] = englishOnly(t[i])
		}
	}
	return v
}

func get(v any, path ...any) any {
	for _, k := range path {
		switch key := k.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = m[key]
		case int:
			a, ok := v.([]any)
			if !ok || key >= len(a) {
				return nil
			}
			v = a[key]
		}
	}
	return v
}

func str(v any, path ...any) any {
	if s, ok := get(v, path...).(string); ok && s != "" {
		return s
	}
	return nil
}

func boolean(v any, path ...any) any {
	if b, ok := get(v, path...).(bool); ok {
		return b
	}
	return nil
}

func float(v any, path ...any) any {
	switch n := get(v, path...).(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	}
	return nil
}

func num(v any, path ...any) any {
	switch n := get(v, path...).(type) {
	case uint64:
		return int64(n)
	case uint32:
		return int64(n)
	case uint16:
		return int64(n)
	case int64:
		return n
	case int32:
		return int64(n)
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return nil
}
