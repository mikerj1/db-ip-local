package main

import (
	"bufio"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

type config struct {
	AccountKey    string
	Host          string
	Port          uint16
	Database      string
	User          string
	Password      string
	ReaderRole    string
	AllowedEgress []netip.Prefix // nil means the guard is off (DBIP_ALLOWED_EGRESS=any)
}

// parseEnvFile reads KEY=VALUE lines. Keys may contain dashes (e.g.
// DB-IP-ACCOUNT-KEY), so this is a small parser rather than shell sourcing.
func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		vals[k] = v
	}
	return vals, sc.Err()
}

// egressAllowed reports whether a download may run from exit IP ip.
func (c config) egressAllowed(ip netip.Addr) bool {
	for _, p := range c.AllowedEgress {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (c config) egressList() string {
	parts := make([]string, len(c.AllowedEgress))
	for i, p := range c.AllowedEgress {
		parts[i] = p.String()
	}
	return strings.Join(parts, ", ")
}

func loadConfig(path string) (config, error) {
	vals, err := parseEnvFile(path)
	if err != nil {
		return config{}, fmt.Errorf("reading %s: %w", path, err)
	}
	// Real environment variables override the file (dashes can't be env names,
	// so DBIP_ACCOUNT_KEY is accepted as an alias).
	get := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := os.LookupEnv(k); ok && v != "" {
				return v
			}
		}
		for _, k := range keys {
			if v := vals[k]; v != "" {
				return v
			}
		}
		return ""
	}

	c := config{
		AccountKey: get("DBIP_ACCOUNT_KEY", "DB-IP-ACCOUNT-KEY"),
		Host:       get("POSTGRES_HOST"),
		Database:   get("POSTGRES_DATABASE"),
		User:       get("POSTGRES_USER"),
		Password:   get("POSTGRES_PW", "POSTGRES_PASSWORD"),
		ReaderRole: get("DBIP_READER_ROLE"),
	}
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	port := get("POSTGRES_PORT")
	if port == "" {
		port = "5432"
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return c, fmt.Errorf("bad POSTGRES_PORT %q", port)
	}
	c.Port = uint16(p)

	// Bandwidth guard: comma-separated CIDRs the download may run from, or
	// "any" to turn the guard off. Required so the choice is always explicit.
	egress := get("DBIP_ALLOWED_EGRESS")
	if egress == "" {
		return c, fmt.Errorf("DBIP_ALLOWED_EGRESS is not set in %s (comma-separated CIDRs, or \"any\" to disable the guard)", path)
	}
	if !strings.EqualFold(egress, "any") {
		for _, part := range strings.Split(egress, ",") {
			p, err := netip.ParsePrefix(strings.TrimSpace(part))
			if err != nil {
				return c, fmt.Errorf("bad DBIP_ALLOWED_EGRESS entry %q: %w", part, err)
			}
			c.AllowedEgress = append(c.AllowedEgress, p.Masked())
		}
	}

	for name, v := range map[string]string{"DB-IP-ACCOUNT-KEY": c.AccountKey, "POSTGRES_DATABASE": c.Database, "POSTGRES_USER": c.User, "DBIP_READER_ROLE": c.ReaderRole} {
		if v == "" {
			return c, fmt.Errorf("%s is not set in %s", name, path)
		}
	}
	return c, nil
}
