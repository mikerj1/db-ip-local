package main

// Self-documentation: GET / (JSON, or HTML for browsers) and GET /openapi.json.
// The field list below drives both, so keep it in step with record (lookup.go).

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"
	"time"
)

const apiVersion = "2.0.0"

const notice = "No API key or other authentication: anyone who can reach this port can query it. " +
	"For private networks and private use only; do not expose it to the internet. " +
	"DB-IP data is licensed for use by the purchaser only; serving it to third parties is outside that license."

type field struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Full        bool   `json:"onlyWithFull"`
	Description string `json:"description"`
}

// fields lists the lookup response: first the api.db-ip.com/v2 fields this
// database has, in that API's order, then the extras that ?full adds.
// Every field except ipAddress is left out when the database has no value.
var fields = []field{
	{"ipAddress", "string", false, "The IP looked up, in canonical form (IPv4-mapped IPv6 is shown as IPv4)."},
	{"continentCode", "string", false, "Two-letter continent code: AF, AN, AS, EU, NA, OC, SA."},
	{"continentName", "string", false, "Continent name in English."},
	{"countryCode", "string", false, "ISO 3166-1 alpha-2 country code."},
	{"countryName", "string", false, "Country name in English."},
	{"isEuMember", "boolean", false, "Whether the country is in the European Union."},
	{"stateProvCode", "string", false, "State or province ISO 3166-2 code, e.g. OH."},
	{"stateProv", "string", false, "State or province name."},
	{"district", "string", false, "District or county name."},
	{"city", "string", false, "City name."},
	{"geonameId", "integer", false, "GeoNames ID of the city."},
	{"zipCode", "string", false, "Zip (postal) code."},
	{"gmtOffset", "number", false, "Current UTC offset in hours for timeZone (follows daylight saving time)."},
	{"timeZone", "string", false, "IANA time zone, e.g. America/New_York."},
	{"latitude", "number", false, "Decimal latitude."},
	{"longitude", "number", false, "Decimal longitude."},
	{"weatherCode", "string", false, "Nearest weather station code."},
	{"asNumber", "integer", false, "Autonomous system number."},
	{"asName", "string", false, "AS organization name. Differs from the web API, which gives the AS handle (e.g. TWC-10796-MIDWEST): this database has no handles."},
	{"isp", "string", false, "Internet service provider name."},
	{"organization", "string", false, "Organization name."},
	{"usageType", "string", false, "hosting, corporate or consumer, as in the web API. Mapped from the database's user type: business is corporate, residential and cellular are consumer."},
	{"isAnycast", "boolean", false, "Whether this is an anycast address."},
	{"network", "string", true, "The matching network in CIDR notation."},
	{"connectionType", "string", true, "Connection type from the database: Corporate, Cable/DSL, Cellular or Dialup."},
	{"userType", "string", true, "User type from the database, before mapping to usageType: business, hosting, residential or cellular."},
	{"continentGeonameId", "integer", true, "GeoNames ID of the continent."},
	{"countryGeonameId", "integer", true, "GeoNames ID of the country."},
	{"stateProvGeonameId", "integer", true, "GeoNames ID of the state or province."},
	{"districtGeonameId", "integer", true, "GeoNames ID of the district."},
	{"districtCode", "string", true, "District code, where the database has one (about a fifth of records)."},
	{"raw", "object", true, "The full DB-IP MMDB record (English names only). Everything in it is also in the fields above."},
}

type endpoint struct {
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Description string            `json:"description"`
	Example     string            `json:"example"`
	Responses   map[string]string `json:"responses"`
}

func endpoints(base string) []endpoint {
	return []endpoint{
		{"GET", "/{ip}", "Look up one IPv4 or IPv6 address.",
			"curl -s " + base + "/1.1.1.1",
			map[string]string{"200": "a lookup object (add ?full for extra fields)", "400": "invalid IP address", "404": "no network matches (e.g. private addresses)", "503": "database unavailable"}},
		{"POST", "/", "Look up many addresses in one request. The body is a JSON array of IP strings: at most 10000 IPs, and at most 1 MiB (1048576 bytes) of body. The answer is an array in the same order; entries for invalid or unknown IPs are error objects. ?full works here too.",
			"curl -s -X POST " + base + "/ -H 'Content-Type: application/json' -d '[\"1.1.1.1\",\"8.8.8.8\"]'",
			map[string]string{"200": "array of lookup or error objects", "400": "body is not a JSON array of strings", "413": "more than 10000 IPs, or body over 1 MiB", "503": "database unavailable"}},
		{"GET", "/healthz", "Loaded data release and a test lookup.",
			"curl -s " + base + "/healthz",
			map[string]string{"200": "status ok", "503": "database unavailable"}},
		{"GET", "/", "This help: JSON, or HTML when a browser asks.",
			"curl -s " + base + "/",
			map[string]string{"200": "help"}},
		{"GET", "/openapi.json", "OpenAPI 3.1 description of this API, for Swagger UI, Postman and similar tools.",
			"curl -s " + base + "/openapi.json",
			map[string]string{"200": "OpenAPI document"}},
	}
}

// baseURL is the address the client used to reach us, so examples work as written.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

type release struct {
	Release  *string    `json:"release"`
	LoadedAt *time.Time `json:"loadedAt"`
	Networks *int64     `json:"networks"`
}

func (s *server) currentRelease(ctx context.Context) *release {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var rel release
	if err := s.pool.QueryRow(ctx, `SELECT release_date, loaded_at, networks FROM public.dbip_refresh_log ORDER BY id DESC LIMIT 1`).
		Scan(&rel.Release, &rel.LoadedAt, &rel.Networks); err != nil {
		return nil
	}
	return &rel
}

type help struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Description string            `json:"description"`
	Notice      string            `json:"notice"`
	Data        *release          `json:"data,omitempty"`
	Endpoints   []endpoint        `json:"endpoints"`
	Options     map[string]string `json:"options"`
	Errors      map[string]string `json:"errors"`
	Fields      []field           `json:"fields"`
	Example     json.RawMessage   `json:"exampleResponse"`
	Clients     map[string]string `json:"clients"`
	OpenAPI     string            `json:"openapi"`
	Missing     []string          `json:"notInThisDatabase"`
	Base        string            `json:"-"`
}

const exampleResponse = `{"ipAddress":"1.1.1.1","continentCode":"OC","continentName":"Oceania","countryCode":"AU",
"countryName":"Australia","isEuMember":false,"stateProvCode":"NSW","stateProv":"New South Wales","city":"Sydney",
"geonameId":2147714,"zipCode":"1001","gmtOffset":11,"timeZone":"Australia/Sydney","latitude":-33.8688,
"longitude":151.209,"weatherCode":"ASXX0112","asNumber":13335,"asName":"Cloudflare, Inc.","isp":"Cloudflare, Inc.",
"usageType":"hosting","isAnycast":true}`

func (s *server) help(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
	h := help{
		Name:        "dbip-api",
		Version:     apiVersion,
		Description: "IP geolocation and ISP lookups from a local copy of the DB-IP IP to Location + ISP database. Responses follow the api.db-ip.com/v2 format for the fields this database has: same names, same order, and fields with no value are left out.",
		Notice:      notice,
		Data:        s.currentRelease(r.Context()),
		Endpoints:   endpoints(base),
		Options: map[string]string{
			"pretty": "Add ?pretty to any request for indented JSON, e.g. " + base + "/1.1.1.1?pretty",
			"full":   "Add ?full to a lookup (GET or POST) for the extra fields marked below, after the standard ones, e.g. " + base + "/1.1.1.1?full",
		},
		Errors: map[string]string{
			"shape": `{"ipAddress": "<input>", "errorCode": "<code>", "error": "<message>"}; ipAddress is absent on whole-request errors`,
			"codes": "INVALID_ADDRESS (400), NOT_FOUND (404, e.g. private addresses), UNAVAILABLE (503), TOO_MANY_ADDRESSES (413), REQUEST_TOO_LARGE (413), INVALID_REQUEST (400). INVALID_ADDRESS, UNAVAILABLE and TOO_MANY_ADDRESSES are also web API codes.",
		},
		Fields:  fields,
		Example: json.RawMessage(exampleResponse),
		Clients: map[string]string{"dbiplookup / dbip / dbiptable": "shell clients in the repo's scripts/ folder (full JSON, one-line summary, markdown table)"},
		OpenAPI: base + "/openapi.json",
		Base:    base,
		Missing: []string{"currencyCode", "currencyName", "phonePrefix", "languages", "linkType", "isCrawler", "crawlerName", "isProxy", "proxyType", "threatLevel", "threatDetails", "the AS handle in asName"},
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := helpHTML.Execute(w, h); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	b, _ := json.MarshalIndent(h, "", "  ")
	writeJSON(w, r, http.StatusOK, b)
}

var helpHTML = template.Must(template.New("help").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>dbip-api</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
body{font:15px/1.5 system-ui,sans-serif;max-width:60rem;margin:2rem auto;padding:0 1rem;color:#222}
h1{margin-bottom:.2rem}code,pre{font:13px ui-monospace,monospace;background:#f4f4f4;border-radius:4px}
code{padding:.1rem .3rem}pre{padding:.7rem;overflow-x:auto;white-space:pre-wrap}
table{border-collapse:collapse;width:100%;margin:.5rem 0 1.5rem}th,td{border-bottom:1px solid #ddd;padding:.35rem .5rem;text-align:left;vertical-align:top}
.notice{border-left:4px solid #c60;background:#fff6ec;padding:.6rem .9rem;margin:1rem 0}.muted{color:#666}
@media (prefers-color-scheme:dark){body{background:#161616;color:#ddd}code,pre{background:#262626}th,td{border-color:#333}.notice{background:#2a1e12}.muted{color:#999}}
</style></head><body>
<h1>dbip-api <span class="muted">{{.Version}}</span></h1>
<p>{{.Description}}</p>
<div class="notice"><strong>Private use only.</strong> {{.Notice}}</div>
{{with .Data}}<p class="muted">Data: DB-IP release {{with .Release}}{{.}}{{end}}{{with .Networks}}, {{.}} networks{{end}}{{with .LoadedAt}}, loaded {{.Format "2006-01-02 15:04 MST"}}{{end}}.</p>{{end}}
<h2>Endpoints</h2>
{{range .Endpoints}}<h3><code>{{.Method}} {{.Path}}</code></h3><p>{{.Description}}</p><pre>{{.Example}}</pre>
<table><tr><th>Status</th><th>Meaning</th></tr>{{range $k, $v := .Responses}}<tr><td>{{$k}}</td><td>{{$v}}</td></tr>{{end}}</table>{{end}}
<h2>Options</h2><p>{{.Options.pretty}}</p><p>{{.Options.full}}</p>
<h2>Errors</h2><p>Errors are JSON: <code>{{.Errors.shape}}</code>.</p><p>Codes: {{.Errors.codes}}</p>
<h2>Response fields</h2>
<p>Fields with no value are left out, as in the web API. Fields marked <em>?full</em> are sent only with that option.</p>
<table><tr><th>Field</th><th>Type</th><th>Description</th></tr>
{{range .Fields}}<tr><td><code>{{.Name}}</code>{{if .Full}} <em>?full</em>{{end}}</td><td>{{.Type}}</td><td>{{.Description}}</td></tr>{{end}}</table>
<p>Not in this database (present in the db-ip.com web API): {{range $i, $m := .Missing}}{{if $i}}, {{end}}{{$m}}{{end}}.</p>
<h2>Example response</h2><pre>{{printf "%s" .Example}}</pre>
<h2>Machine-readable</h2><p>OpenAPI 3.1: <a href="{{.OpenAPI}}">{{.OpenAPI}}</a>. JSON version of this page: <code>curl -s {{.Base}}/</code></p>
</body></html>`))

func (s *server) openapi(w http.ResponseWriter, r *http.Request) {
	props := map[string]any{}
	required := []string{}
	for _, f := range fields {
		d := f.Description
		if f.Full {
			d = "Only with ?full. " + d
		}
		props[f.Name] = map[string]any{"type": f.Type, "description": d}
	}
	required = append(required, "ipAddress") // the rest are left out when unknown
	ref := func(n string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + n} }
	jsonContent := func(schema any) map[string]any {
		return map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": schema}}}
	}
	resp := func(desc string, schema any) map[string]any {
		m := jsonContent(schema)
		m["description"] = desc
		return m
	}
	errResp := func(desc string) map[string]any { return resp(desc, ref("Error")) }
	full := map[string]any{"name": "full", "in": "query", "required": false, "allowEmptyValue": true,
		"description": "Add the extra fields (network, connectionType, userType, GeoNames IDs, districtCode, raw).", "schema": map[string]any{"type": "boolean"}}
	pretty := map[string]any{"name": "pretty", "in": "query", "required": false, "allowEmptyValue": true,
		"description": "Indent the JSON response.", "schema": map[string]any{"type": "boolean"}}

	doc := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "dbip-api",
			"license":     map[string]any{"name": "MIT (this software; DB-IP data is licensed for use by the purchaser only)", "identifier": "MIT"},
			"version":     apiVersion,
			"description": "IP geolocation and ISP lookups from a local copy of the DB-IP IP to Location + ISP database.\n\n" + notice,
		},
		"servers":  []any{map[string]any{"url": baseURL(r)}},
		"security": []any{}, // explicitly none: no API key or other authentication
		"paths": map[string]any{
			"/{ip}": map[string]any{"get": map[string]any{
				"operationId": "lookup",
				"summary":     "Look up one IP address",
				"parameters": []any{
					map[string]any{"name": "ip", "in": "path", "required": true, "description": "IPv4 or IPv6 address",
						"schema": map[string]any{"type": "string"}, "example": "1.1.1.1"},
					pretty,
					full,
				},
				"responses": map[string]any{
					"200": resp("Lookup result", ref("Lookup")),
					"400": errResp("Invalid IP address"),
					"404": errResp("No network matches"),
					"503": errResp("Database unavailable"),
				},
			}},
			"/": map[string]any{
				"get": map[string]any{
					"operationId": "help", "summary": "Usage help (JSON, or HTML for browsers)",
					"parameters": []any{pretty},
					"responses":  map[string]any{"200": map[string]any{"description": "Help document"}},
				},
				"post": map[string]any{
					"operationId": "batchLookup",
					"summary":     "Look up many IP addresses",
					"description": "At most 10000 IPs and 1 MiB (1048576 bytes) of request body. Results come back in input order.",
					"parameters":  []any{pretty, full},
					"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{
						"schema":  map[string]any{"type": "array", "maxItems": maxBatch, "items": map[string]any{"type": "string"}},
						"example": []string{"1.1.1.1", "8.8.8.8"},
					}}},
					"responses": map[string]any{
						"200": resp("One entry per input IP, in the same order", map[string]any{
							"type": "array", "items": map[string]any{"anyOf": []any{ref("Lookup"), ref("Error")}}}),
						"400": resp("Body is not a JSON array of strings", ref("BatchError")),
						"413": resp("More than 10000 IPs, or request body over 1 MiB (1048576 bytes)", ref("BatchError")),
						"503": resp("Database unavailable", ref("BatchError")),
					},
				},
			},
			"/healthz": map[string]any{"get": map[string]any{
				"operationId": "health", "summary": "Loaded data release and a test lookup",
				"responses": map[string]any{
					"200": resp("Healthy", ref("Health")),
					"503": resp("Database unavailable", ref("Health")),
				},
			}},
			"/openapi.json": map[string]any{"get": map[string]any{
				"operationId": "openapi", "summary": "This document",
				"responses": map[string]any{"200": map[string]any{"description": "OpenAPI document"}},
			}},
		},
		"components": map[string]any{"schemas": map[string]any{
			"Lookup": map[string]any{"type": "object", "properties": props, "required": required},
			"Error": map[string]any{"type": "object", "required": []string{"ipAddress", "errorCode", "error"}, "properties": map[string]any{
				"ipAddress": map[string]any{"type": "string", "description": "The input as given"},
				"errorCode": map[string]any{"type": "string", "enum": []string{"INVALID_ADDRESS", "NOT_FOUND", "UNAVAILABLE"}},
				"error":     map[string]any{"type": "string", "description": "Human-readable message"},
			}},
			"BatchError": map[string]any{"type": "object", "required": []string{"errorCode", "error"}, "properties": map[string]any{
				"errorCode": map[string]any{"type": "string", "enum": []string{"INVALID_REQUEST", "TOO_MANY_ADDRESSES", "REQUEST_TOO_LARGE", "UNAVAILABLE"}},
				"error":     map[string]any{"type": "string"},
			}},
			"Health": map[string]any{"type": "object", "properties": map[string]any{
				"status":     map[string]any{"type": "string", "enum": []string{"ok", "error"}},
				"release":    map[string]any{"type": []string{"string", "null"}},
				"loadedAt":   map[string]any{"type": []string{"string", "null"}, "format": "date-time"},
				"networks":   map[string]any{"type": []string{"integer", "null"}},
				"testLookup": map[string]any{"type": []string{"string", "null"}, "description": "Country code found for 8.8.8.8"},
			}},
		}},
	}
	b, _ := json.Marshal(doc)
	writeJSON(w, r, http.StatusOK, b)
}
