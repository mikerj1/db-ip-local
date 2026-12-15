// dbip-api serves lookups from the local DB-IP copy (schema dbip) over HTTP.
//
//	GET  /{ip}        one lookup, shaped like the api.db-ip.com/v2 response
//	POST /            batch: body is a JSON array of IP strings; answer is an array in the same order
//	GET  /healthz     loaded release and a test lookup
//	GET  /            usage help (JSON, or HTML for browsers)
//	GET  /openapi.json  OpenAPI 3.1 description
//
// Add ?pretty to any request for indented JSON, and ?full to a lookup for extra
// fields (network, connection and user type, GeoNames IDs, the raw MMDB record).
//
// No API key or other authentication: anyone who can reach the port can query it.
// Run it only on a private network, for private use. Do not expose it to the
// internet. DB-IP data is licensed for use by the purchaser only; serving it to
// third parties is outside that license.
//
// Configuration comes from the environment:
//
//	DBIP_API_LISTEN   address to listen on (default 0.0.0.0:13000)
//	PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD (or PGPASSFILE)
//	                  standard libpq variables for the read-only connection
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // zone data for names the system lacks

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	maxBatch     = 10000   // IPs per POST
	maxBodyBytes = 1 << 20 // POST body size (1 MiB): ample for 10000 IPv6 addresses
)

type server struct{ pool *pgxpool.Pool }

func main() {
	log.SetFlags(0) // journald adds timestamps
	listen := os.Getenv("DBIP_API_LISTEN")
	if listen == "" {
		listen = "0.0.0.0:13000"
	}

	pc, err := pgxpool.ParseConfig("") // reads PG* variables and ~/.pgpass
	if err != nil {
		log.Fatalf("postgres config: %v", err)
	}
	// No named prepared statements: works through pgbouncer, and every query
	// resolves dbip.lookup afresh, so a refresh's schema swap is picked up at once.
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	pc.MaxConns = 16
	pc.MaxConnIdleTime = 5 * time.Minute

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("postgres %s@%s:%d/%s: %v", pc.ConnConfig.User, pc.ConnConfig.Host, pc.ConnConfig.Port, pc.ConnConfig.Database, err)
	}

	s := &server{pool: pool}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /{ip}", s.lookup)
	mux.HandleFunc("POST /{$}", s.batch)
	mux.HandleFunc("GET /{$}", s.help)
	mux.HandleFunc("GET /openapi.json", s.openapi)

	srv := &http.Server{
		Addr:              listen,
		Handler:           accessLog(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Printf("dbip-api listening on %s (postgres %s@%s:%d/%s)", listen,
		pc.ConnConfig.User, pc.ConnConfig.Host, pc.ConnConfig.Port, pc.ConnConfig.Database)
	log.Printf("no API key or authentication: private networks and private use only; DB-IP data is licensed for the purchaser's use only")
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// parseIP accepts IPv4/IPv6 without a zone and returns its canonical form.
func parseIP(s string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || a.Zone() != "" {
		return "", false
	}
	return a.Unmap().String(), true
}

func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	in := r.PathValue("ip")
	ip, ok := parseIP(in)
	if !ok {
		writeJSON(w, r, http.StatusBadRequest, errorJSON(in, errInvalidAddress, "invalid IP address"))
		return
	}
	full := r.URL.Query().Has("full")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rec, found, err := scanRecord(s.pool.QueryRow(ctx, singleSQL, ip, full), ip, full)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || (err == nil && !found):
		writeJSON(w, r, http.StatusNotFound, errorJSON(ip, errNotFound, "not found"))
	case err != nil:
		log.Printf("lookup %s: %v", ip, err)
		writeJSON(w, r, http.StatusServiceUnavailable, errorJSON(ip, errUnavailable, "lookup failed"))
	default:
		b, _ := json.Marshal(rec)
		writeJSON(w, r, http.StatusOK, b)
	}
}

func (s *server) batch(w http.ResponseWriter, r *http.Request) {
	var in []string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, errorJSON("", errTooLarge, fmt.Sprintf("request body over %d bytes (1 MiB)", maxBodyBytes)))
			return
		}
		writeJSON(w, r, http.StatusBadRequest, errorJSON("", errBadRequest, "body must be a JSON array of IP address strings"))
		return
	}
	if len(in) > maxBatch {
		writeJSON(w, r, http.StatusRequestEntityTooLarge, errorJSON("", errTooMany, fmt.Sprintf("at most %d IPs per request", maxBatch)))
		return
	}
	full := r.URL.Query().Has("full")

	// Look up only the valid ones; fill invalid and not-found entries in afterwards.
	results := make([][]byte, len(in))
	var valid []string
	var idx []int
	for i, v := range in {
		if ip, ok := parseIP(v); ok {
			valid = append(valid, ip)
			idx = append(idx, i)
		} else {
			results[i] = errorJSON(v, errInvalidAddress, "invalid IP address")
		}
	}
	if len(valid) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		fail := func(err error, got int) {
			log.Printf("batch: %v (%d of %d rows)", err, got, len(valid))
			writeJSON(w, r, http.StatusServiceUnavailable, errorJSON("", errUnavailable, "lookup failed"))
		}
		rows, err := s.pool.Query(ctx, batchSQL, valid, full)
		if err != nil {
			fail(err, 0)
			return
		}
		j := 0
		for rows.Next() {
			rec, found, err := scanRecord(rows, valid[j], full)
			if err != nil {
				rows.Close()
				fail(err, j)
				return
			}
			if found {
				results[idx[j]], _ = json.Marshal(rec)
			} else {
				results[idx[j]] = errorJSON(valid[j], errNotFound, "not found")
			}
			j++
		}
		if err := rows.Err(); err != nil || j != len(valid) {
			fail(err, j)
			return
		}
	}

	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, b := range results {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(b)
	}
	buf.WriteByte(']')
	writeJSON(w, r, http.StatusOK, buf.Bytes())
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var out string
	err := s.pool.QueryRow(ctx, `
SELECT json_build_object(
  'status',      'ok',
  'release',     (SELECT release_date FROM public.dbip_refresh_log ORDER BY id DESC LIMIT 1),
  'loadedAt',    (SELECT loaded_at FROM public.dbip_refresh_log ORDER BY id DESC LIMIT 1),
  'networks',    (SELECT networks FROM public.dbip_refresh_log ORDER BY id DESC LIMIT 1),
  'testLookup',  (SELECT country_code FROM dbip.lookup('8.8.8.8')))::text`).Scan(&out)
	if err != nil {
		log.Printf("health: %v", err)
		writeJSON(w, r, http.StatusServiceUnavailable, []byte(`{"status":"error"}`))
		return
	}
	writeJSON(w, r, http.StatusOK, []byte(out))
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	if r.URL.Query().Has("pretty") {
		var buf bytes.Buffer
		if json.Indent(&buf, body, "", "  ") == nil {
			body = buf.Bytes()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
	w.Write([]byte("\n"))
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) { s.status = code; s.ResponseWriter.WriteHeader(code) }

func accessLog(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(sw, r)
		log.Printf("%s %s %s %d %s", r.RemoteAddr, r.Method, r.URL.RequestURI(), sw.status, time.Since(start).Round(time.Microsecond))
	})
}
