package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	accountAPI = "https://db-ip.com/account/%s/db/ip-to-location-isp/"
	selfIPAPI  = "https://api.db-ip.com/v2/free/self"
)

type release struct {
	URL  string `json:"url"`
	Name string `json:"name"`
	Date string `json:"date"`
	Size int64  `json:"size"`
	Rows int64  `json:"rows"`
	MD5  string `json:"md5sum"`
	SHA1 string `json:"sha1sum"`
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

func fetchRelease(ctx context.Context, cfg config) (release, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf(accountAPI, cfg.AccountKey), nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		// Don't echo the URL: it contains the account key.
		return release{}, errors.New("querying db-ip account API failed: " + strings.ReplaceAll(err.Error(), cfg.AccountKey, "<key>"))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return release{}, fmt.Errorf("db-ip account API returned HTTP %d: %.200s", resp.StatusCode, body)
	}
	var files map[string]release
	if err := json.Unmarshal(body, &files); err != nil {
		return release{}, fmt.Errorf("db-ip account API: unexpected response: %.200s", body)
	}
	rel, ok := files["mmdb"]
	if !ok || rel.URL == "" || rel.SHA1 == "" {
		return release{}, fmt.Errorf("db-ip account API: no mmdb entry in response (formats: %v)", keys(files))
	}
	rel.MD5, rel.SHA1 = strings.ToLower(rel.MD5), strings.ToLower(rel.SHA1)
	return rel, nil
}

// checkEgress refuses to start the multi-GB download from outside the allowed
// network unless the operator confirms.
func checkEgress(ctx context.Context, cfg config, rel release, preConfirmed bool) error {
	if cfg.AllowedEgress == nil {
		log.Printf("egress guard disabled (DBIP_ALLOWED_EGRESS=any)")
		return nil
	}
	ip, err := currentExitIP(ctx)
	switch {
	case err == nil && cfg.egressAllowed(ip):
		log.Printf("exit IP %s is inside the allowed egress (%s); proceeding", ip, cfg.egressList())
		return nil
	case err == nil:
		log.Printf("WARNING: exit IP %s is OUTSIDE the allowed egress (%s)", ip, cfg.egressList())
	default:
		log.Printf("WARNING: could not determine exit IP (%v)", err)
	}
	if preConfirmed {
		log.Printf("-confirm-offnet given; downloading anyway")
		return nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return errors.New("off-network download needs confirmation but there is no terminal; re-run interactively or pass -confirm-offnet")
	}
	defer tty.Close()
	fmt.Fprintf(tty, "This will download %s (%s). Type 'yes' to continue: ", rel.Name, humanBytes(rel.Size))
	answer, _ := bufio.NewReader(tty).ReadString('\n')
	if strings.TrimSpace(strings.ToLower(answer)) != "yes" {
		return errors.New("download not confirmed; aborted")
	}
	return nil
}

func currentExitIP(ctx context.Context) (netip.Addr, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", selfIPAPI, nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer resp.Body.Close()
	var v struct {
		IPAddress string `json:"ipAddress"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&v); err != nil {
		return netip.Addr{}, err
	}
	a, err := netip.ParseAddr(v.IPAddress)
	return a.Unmap(), err
}

// downloadRelease downloads (resuming a partial file if present), verifies the
// checksum, and returns the path of the decompressed .mmdb.
func downloadRelease(ctx context.Context, rel release, dataDir string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", err
	}
	gzPath := filepath.Join(dataDir, filepath.Base(rel.Name))
	mmdbPath := strings.TrimSuffix(gzPath, ".gz")
	if !strings.HasSuffix(mmdbPath, ".mmdb") {
		mmdbPath += ".mmdb"
	}

	// Reuse an already-verified extraction (e.g. a load that failed later).
	if ok, _ := fileMatches(mmdbPath, rel); ok {
		log.Printf("using already-downloaded %s", mmdbPath)
		return mmdbPath, nil
	}
	if ok, _ := fileMatches(gzPath, rel); !ok {
		if err := fetchFile(ctx, rel, gzPath); err != nil {
			return "", err
		}
	}
	return extractAndVerify(gzPath, mmdbPath, rel)
}

func fetchFile(ctx context.Context, rel release, dest string) error {
	part := dest + ".part"
	var offset int64
	if st, err := os.Stat(part); err == nil {
		offset = st.Size()
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", rel.URL, nil)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	client := &http.Client{} // no overall timeout for the big transfer
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download failed: %v", errors.Unwrap(err))
	}
	defer resp.Body.Close()

	flags := os.O_CREATE | os.O_WRONLY
	switch resp.StatusCode {
	case http.StatusPartialContent:
		flags |= os.O_APPEND
		log.Printf("resuming download of %s at %s", rel.Name, humanBytes(offset))
	case http.StatusOK:
		flags |= os.O_TRUNC
		offset = 0
		log.Printf("downloading %s", rel.Name)
	default:
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	total := offset + resp.ContentLength
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	pr := &progressReader{r: resp.Body, done: offset, total: total, label: "download"}
	if _, err := io.Copy(f, pr); err != nil {
		f.Close()
		return fmt.Errorf("download interrupted (re-run to resume): %w", err)
	}
	pr.finish()
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(part, dest)
}

// extractAndVerify accepts the checksum on either the compressed file or the
// decompressed MMDB (db-ip's API doesn't say which one it publishes).
func extractAndVerify(gzPath, mmdbPath string, rel release) (string, error) {
	rawOK, err := fileMatches(gzPath, rel)
	if err != nil {
		return "", err
	}
	if rawOK {
		log.Printf("checksum OK (compressed file)")
	}
	in, err := os.Open(gzPath)
	if err != nil {
		return "", err
	}
	defer in.Close()
	br := bufio.NewReaderSize(in, 1<<20)
	magic, _ := br.Peek(2)
	if len(magic) < 2 || magic[0] != 0x1f || magic[1] != 0x8b {
		// Not gzipped: the "gz" file is the MMDB itself.
		if !rawOK {
			return "", fmt.Errorf("checksum mismatch for %s", gzPath)
		}
		in.Close()
		return mmdbPath, os.Rename(gzPath, mmdbPath)
	}
	zr, err := gzip.NewReader(br)
	if err != nil {
		return "", err
	}
	tmp := mmdbPath + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	m, s := md5.New(), sha1.New()
	log.Printf("decompressing to %s", mmdbPath)
	if _, err := io.Copy(io.MultiWriter(out, m, s), zr); err != nil {
		out.Close()
		return "", fmt.Errorf("decompress: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if !rawOK {
		if !sumsMatch(m, s, rel) {
			os.Remove(tmp)
			return "", fmt.Errorf("checksum mismatch: neither %s nor its contents match md5 %s / sha1 %s (delete it and re-run)", gzPath, rel.MD5, rel.SHA1)
		}
		log.Printf("checksum OK (decompressed MMDB)")
	}
	return mmdbPath, os.Rename(tmp, mmdbPath)
}

func fileMatches(path string, rel release) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	m, s := md5.New(), sha1.New()
	if _, err := io.Copy(io.MultiWriter(m, s), f); err != nil {
		return false, err
	}
	return sumsMatch(m, s, rel), nil
}

func sumsMatch(m, s hash.Hash, rel release) bool {
	return hex.EncodeToString(s.Sum(nil)) == rel.SHA1 && (rel.MD5 == "" || hex.EncodeToString(m.Sum(nil)) == rel.MD5)
}

// prepareLocalFile handles -file: decompress a .gz into dataDir if needed.
func prepareLocalFile(_ context.Context, path, dataDir string) (string, error) {
	if !strings.HasSuffix(path, ".gz") {
		return path, nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", err
	}
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(dataDir, strings.TrimSuffix(filepath.Base(path), ".gz"))
	out, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	defer out.Close()
	_, err = io.Copy(out, zr)
	return dest, err
}

func cleanupDownloads(dataDir string) {
	for _, pat := range []string{"*.mmdb", "*.mmdb.gz", "*.part"} {
		files, _ := filepath.Glob(filepath.Join(dataDir, pat))
		for _, f := range files {
			os.Remove(f)
		}
	}
}

type progressReader struct {
	r           io.Reader
	done, total int64
	label       string
	last        time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if time.Since(p.last) > 5*time.Second {
		p.last = time.Now()
		if p.total > 0 {
			log.Printf("%s: %s / %s (%.0f%%)", p.label, humanBytes(p.done), humanBytes(p.total), 100*float64(p.done)/float64(p.total))
		} else {
			log.Printf("%s: %s", p.label, humanBytes(p.done))
		}
	}
	return n, err
}

func (p *progressReader) finish() { log.Printf("%s: complete, %s", p.label, humanBytes(p.done)) }

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
