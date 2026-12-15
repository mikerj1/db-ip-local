package main

// Lookup records, shaped like the api.db-ip.com/v2 response.

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// record is one lookup result. Field order and names follow api.db-ip.com/v2
// (only the fields this database has); like that API, a field with no value is
// left out rather than sent as null. The fields after IsAnycast are extras,
// sent only when the request asks for ?full.
type record struct {
	IPAddress     string   `json:"ipAddress"`
	ContinentCode *string  `json:"continentCode,omitempty"`
	ContinentName *string  `json:"continentName,omitempty"`
	CountryCode   *string  `json:"countryCode,omitempty"`
	CountryName   *string  `json:"countryName,omitempty"`
	IsEuMember    *bool    `json:"isEuMember,omitempty"`
	StateProvCode *string  `json:"stateProvCode,omitempty"`
	StateProv     *string  `json:"stateProv,omitempty"`
	District      *string  `json:"district,omitempty"`
	City          *string  `json:"city,omitempty"`
	GeonameID     *int64   `json:"geonameId,omitempty"`
	ZipCode       *string  `json:"zipCode,omitempty"`
	GmtOffset     *float64 `json:"gmtOffset,omitempty"`
	TimeZone      *string  `json:"timeZone,omitempty"`
	Latitude      *float64 `json:"latitude,omitempty"`
	Longitude     *float64 `json:"longitude,omitempty"`
	WeatherCode   *string  `json:"weatherCode,omitempty"`
	AsNumber      *int64   `json:"asNumber,omitempty"`
	AsName        *string  `json:"asName,omitempty"`
	ISP           *string  `json:"isp,omitempty"`
	Organization  *string  `json:"organization,omitempty"`
	UsageType     *string  `json:"usageType,omitempty"`
	IsAnycast     *bool    `json:"isAnycast,omitempty"`

	// Extras (?full).
	Network            *string         `json:"network,omitempty"`
	ConnectionType     *string         `json:"connectionType,omitempty"`
	UserType           *string         `json:"userType,omitempty"`
	ContinentGeonameID *int64          `json:"continentGeonameId,omitempty"`
	CountryGeonameID   *int64          `json:"countryGeonameId,omitempty"`
	StateProvGeonameID *int64          `json:"stateProvGeonameId,omitempty"`
	DistrictGeonameID  *int64          `json:"districtGeonameId,omitempty"`
	DistrictCode       *string         `json:"districtCode,omitempty"`
	Raw                json.RawMessage `json:"raw,omitempty"`
}

// lookupCols are scanned by scanRecord, in this order. $2 says whether to send
// the raw record (it is most of the row's size, so it is skipped by default).
const lookupCols = `l.network::text,
  NULLIF(l.continent_code, ''), NULLIF(l.continent_name, ''),
  NULLIF(l.country_code, ''), NULLIF(l.country_name, ''), l.is_in_european_union,
  NULLIF(l.stateprov_code, ''), NULLIF(l.stateprov, ''), NULLIF(l.district, ''), NULLIF(l.city, ''),
  l.city_geoname_id, NULLIF(l.postal_code, ''), NULLIF(l.time_zone, ''),
  l.latitude, l.longitude, NULLIF(l.weather_code, ''),
  l.asn, NULLIF(l.as_organization, ''), NULLIF(l.isp, ''), NULLIF(l.organization, ''),
  NULLIF(l.user_type, ''), l.is_anycast, NULLIF(l.connection_type, ''),
  (l.raw #>> '{continent,geoname_id}')::bigint, l.country_geoname_id,
  (l.raw #>> '{subdivisions,0,geoname_id}')::bigint, (l.raw #>> '{subdivisions,1,geoname_id}')::bigint,
  NULLIF(l.raw #>> '{subdivisions,1,iso_code}', ''),
  CASE WHEN $2::bool THEN l.raw::text END`

var (
	singleSQL = `SELECT ` + lookupCols + ` FROM dbip.lookup($1::inet) l`
	// A row per input IP, in input order; all columns are null when nothing matches.
	batchSQL = `SELECT ` + lookupCols + `
FROM unnest($1::text[]) WITH ORDINALITY q(ip, n)
LEFT JOIN LATERAL dbip.lookup(q.ip::inet) l ON true
ORDER BY q.n`
)

// scanRecord reads one row of lookupCols. found is false when the row is the
// all-null result of a batch IP that matched no network.
func scanRecord(row pgx.Row, ip string, full bool) (rec record, found bool, err error) {
	var raw *string
	rec.IPAddress = ip
	err = row.Scan(&rec.Network,
		&rec.ContinentCode, &rec.ContinentName,
		&rec.CountryCode, &rec.CountryName, &rec.IsEuMember,
		&rec.StateProvCode, &rec.StateProv, &rec.District, &rec.City,
		&rec.GeonameID, &rec.ZipCode, &rec.TimeZone,
		&rec.Latitude, &rec.Longitude, &rec.WeatherCode,
		&rec.AsNumber, &rec.AsName, &rec.ISP, &rec.Organization,
		&rec.UserType, &rec.IsAnycast, &rec.ConnectionType,
		&rec.ContinentGeonameID, &rec.CountryGeonameID,
		&rec.StateProvGeonameID, &rec.DistrictGeonameID,
		&rec.DistrictCode, &raw)
	if err != nil || rec.Network == nil {
		return rec, false, err
	}
	rec.UsageType = usageType(rec.UserType)
	rec.GmtOffset = gmtOffset(rec.TimeZone)
	if full {
		if raw != nil {
			rec.Raw = json.RawMessage(*raw)
		}
	} else {
		rec.Network, rec.ConnectionType, rec.UserType = nil, nil, nil
		rec.ContinentGeonameID, rec.CountryGeonameID = nil, nil
		rec.StateProvGeonameID, rec.DistrictGeonameID, rec.DistrictCode = nil, nil, nil
	}
	return rec, true, nil
}

// usageType maps the database's user type onto the values api.db-ip.com/v2
// documents for usageType: hosting, corporate, consumer, reserved.
func usageType(userType *string) *string {
	if userType == nil {
		return nil
	}
	m := map[string]string{
		"business":    "corporate",
		"hosting":     "hosting",
		"residential": "consumer",
		"cellular":    "consumer", // mobile subscribers; the web API has no separate value
	}
	if v, ok := m[*userType]; ok {
		return &v
	}
	return userType // unknown value: pass it through
}

// gmtOffset is computed here, not in Postgres: Postgres uses the system's zone
// files and fails the whole query on a name it doesn't know (Ubuntu ships old
// names such as Europe/Kiev only in tzdata-legacy). Go falls back to its own
// embedded copy (time/tzdata), and an unknown zone just leaves gmtOffset out.
var tzCache sync.Map // zone name -> *time.Location, or nil if unknown

func gmtOffset(tz *string) *float64 {
	if tz == nil {
		return nil
	}
	v, ok := tzCache.Load(*tz)
	if !ok {
		loc, err := time.LoadLocation(*tz)
		if err != nil {
			log.Printf("unknown time zone %q: gmtOffset left out", *tz)
			loc = nil
		}
		v, _ = tzCache.LoadOrStore(*tz, loc)
	}
	loc, _ := v.(*time.Location)
	if loc == nil {
		return nil
	}
	_, secs := time.Now().In(loc).Zone()
	off := float64(secs) / 3600
	return &off
}

// Errors carry an errorCode like api.db-ip.com/v2 errors, plus the IP they are about.
const (
	errInvalidAddress = "INVALID_ADDRESS"    // as the web API
	errNotFound       = "NOT_FOUND"          // no network matches (e.g. private addresses)
	errUnavailable    = "UNAVAILABLE"        // as the web API: database unavailable
	errTooMany        = "TOO_MANY_ADDRESSES" // as the web API: batch over the limit
	errTooLarge       = "REQUEST_TOO_LARGE"  // batch body over 1 MiB
	errBadRequest     = "INVALID_REQUEST"    // batch body is not a JSON array of strings
)

type apiError struct {
	IPAddress string `json:"ipAddress,omitempty"`
	ErrorCode string `json:"errorCode"`
	Error     string `json:"error"`
}

func errorJSON(ip, code, msg string) []byte {
	b, _ := json.Marshal(apiError{ip, code, msg})
	return b
}
