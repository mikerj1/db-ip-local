// dbip-api serves lookups from the local DB-IP copy (schema dbip) over HTTP.
//
//	GET  /{ip}        one lookup: API-style fields, network, and the raw MMDB record
//	POST /            batch: body is a JSON array of IP strings; answer is an array in the same order
//	GET  /healthz     loaded release and a test lookup
//	GET  /            usage help (JSON, or HTML for browsers)
//	GET  /openapi.json  OpenAPI 3.1 description
//
// Add ?pretty to any request for indented JSON.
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
	"strconv"
	"strings"
	"sync"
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

// objectSQL builds the response object for one IP; %[1]s is the IP expression.
// Field names and order follow api.db-ip.com/v2. Fields that the Location+ISP
// database does not have (currency, languages, threat data, AS handle) are absent;
// asName is the AS organization name.
const objectSQL = `json_build_object(
  'ipAddress',      %[1]s,
  'network',        l.network,
  'continentCode',  l.continent_code,
  'continentName',  l.continent_name,
  'countryCode',    l.country_code,
  'countryName',    l.country_name,
  'isEuMember',     l.is_in_european_union,
  'stateProvCode',  l.stateprov_code,
  'stateProv',      l.stateprov,
  'district',       l.district,
  'city',           l.city,
  'geonameId',      l.city_geoname_id,
  'zipCode',        l.postal_code,
  'gmtOffset',      NULL::float8, -- filled in by fillOffset
  'timeZone',       l.time_zone,
  'latitude',       l.latitude,
  'longitude',      l.longitude,
  'weatherCode',    l.weather_code,
  'asNumber',       l.asn,
  'asName',         l.as_organization,
  'isp',            l.isp,
  'organization',   l.organization,
  'connectionType', l.connection_type,
  'usageType',      l.user_type,
  'isAnycast',      l.is_anycast,
  'raw',            l.raw)`

var (
	singleSQL = fmt.Sprintf(`SELECT %s::text, l.time_zone FROM (SELECT $1::text AS ip) q, dbip.lookup(q.ip::inet) l`, fmt.Sprintf(objectSQL, "q.ip"))
	batchSQL  = fmt.Sprintf(`SELECT x.obj, x.time_zone
FROM unnest($1::text[]) WITH ORDINALITY q(ip, n)
LEFT JOIN LATERAL (SELECT %s::text AS obj, l.time_zone FROM dbip.lookup(q.ip::inet) l) x ON true
ORDER BY q.n`, fmt.Sprintf(objectSQL, "q.ip"))
)

// gmtOffset is computed here, not in Postgres: Postgres uses the system's zone
// files and fails the whole query on a name it doesn't know (Ubuntu ships old
// names such as Europe/Kiev only in tzdata-legacy). Go falls back to its own
// embedded copy (time/tzdata), and an unknown zone just leaves gmtOffset null.
var (
	tzCache      sync.Map // zone name -> *time.Location, or nil if unknown
	offsetNull   = []byte(`"gmtOffset" : null`)
	offsetPrefix = []byte(`"gmtOffset" : `)
)

func fillOffset(obj []byte, tz *string) []byte {
	if tz == nil || *tz == "" {
		return obj
	}
	v, ok := tzCache.Load(*tz)
	if !ok {
		loc, err := time.LoadLocation(*tz)
		if err != nil {
			log.Printf("unknown time zone %q: gmtOffset left null", *tz)
			loc = nil
		}
		v, _ = tzCache.LoadOrStore(*tz, loc)
	}
	loc, _ := v.(*time.Location)
	if loc == nil {
		return obj
	}
	_, secs := time.Now().In(loc).Zone()
	val := strconv.FormatFloat(float64(secs)/3600, 'f', -1, 64)
	return bytes.Replace(obj, offsetNull, append(append([]byte{}, offsetPrefix...), val...), 1)
}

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

func errorJSON(ip, msg string) []byte {
	b, _ := json.Marshal(struct {
		IP    string `json:"ipAddress"`
		Error string `json:"error"`
	}{ip, msg})
	return b
}

func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("ip")
	ip, ok := parseIP(raw)
	if !ok {
		writeJSON(w, r, http.StatusBadRequest, errorJSON(raw, "invalid IP address"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var out string
	var tz *string
	err := s.pool.QueryRow(ctx, singleSQL, ip).Scan(&out, &tz)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeJSON(w, r, http.StatusNotFound, errorJSON(ip, "not found"))
	case err != nil:
		log.Printf("lookup %s: %v", ip, err)
		writeJSON(w, r, http.StatusServiceUnavailable, errorJSON(ip, "lookup failed"))
	default:
		writeJSON(w, r, http.StatusOK, fillOffset([]byte(out), tz))
	}
}

func (s *server) batch(w http.ResponseWriter, r *http.Request) {
	var in []string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, r, http.StatusRequestEntityTooLarge, []byte(fmt.Sprintf(`{"error":"request body over %d bytes (1 MiB)"}`, maxBodyBytes)))
			return
		}
		writeJSON(w, r, http.StatusBadRequest, []byte(`{"error":"body must be a JSON array of IP address strings"}`))
		return
	}
	if len(in) > maxBatch {
		writeJSON(w, r, http.StatusRequestEntityTooLarge, []byte(fmt.Sprintf(`{"error":"at most %d IPs per request"}`, maxBatch)))
		return
	}

	// Look up only the valid ones; fill invalid and not-found entries in afterwards.
	results := make([][]byte, len(in))
	var valid []string
	var idx []int
	for i, v := range in {
		if ip, ok := parseIP(v); ok {
			valid = append(valid, ip)
			idx = append(idx, i)
		} else {
			results[i] = errorJSON(v, "invalid IP address")
		}
	}
	if len(valid) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		rows, err := s.pool.Query(ctx, batchSQL, valid)
		if err != nil {
			log.Printf("batch: %v", err)
			writeJSON(w, r, http.StatusServiceUnavailable, []byte(`{"error":"lookup failed"}`))
			return
		}
		j := 0
		for rows.Next() {
			var obj, tz *string
			if err := rows.Scan(&obj, &tz); err != nil {
				break
			}
			if obj == nil {
				results[idx[j]] = errorJSON(valid[j], "not found")
			} else {
				results[idx[j]] = fillOffset([]byte(*obj), tz)
			}
			j++
		}
		if err := rows.Err(); err != nil || j != len(valid) {
			log.Printf("batch: %v (%d of %d rows)", err, j, len(valid))
			writeJSON(w, r, http.StatusServiceUnavailable, []byte(`{"error":"lookup failed"}`))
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
