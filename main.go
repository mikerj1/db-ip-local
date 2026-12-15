// dbip-refresh: download the DB-IP "IP to Location + ISP" MMDB and load it into
// a local PostgreSQL database, swapping it in atomically and granting read
// access to the reader role.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"time"
)

type options struct {
	envFile      string
	dataDir      string
	localFile    string
	force        bool
	check        bool
	grantsOnly   bool
	confirmOff   bool
	keepPrevious bool
	keepFiles    bool
}

func main() {
	var o options
	flag.StringVar(&o.envFile, "env", ".env", "path to .env file")
	flag.StringVar(&o.dataDir, "data-dir", "data", "directory for downloaded files")
	flag.StringVar(&o.localFile, "file", "", "load this local .mmdb (or .mmdb.gz) instead of downloading")
	flag.BoolVar(&o.force, "force", false, "reload even if the latest release is already loaded")
	flag.BoolVar(&o.check, "check", false, "only show latest release vs loaded release; download nothing")
	flag.BoolVar(&o.grantsOnly, "grants-only", false, "only (re)apply reader grants and verify them")
	flag.BoolVar(&o.confirmOff, "confirm-offnet", false, "pre-confirm downloading from outside the allowed egress network (for non-interactive use)")
	flag.BoolVar(&o.keepPrevious, "keep-previous", false, "keep the previous copy as schema dbip_old instead of dropping it")
	flag.BoolVar(&o.keepFiles, "keep-files", false, "keep downloaded .gz and extracted .mmdb after a successful load")
	flag.Parse()
	log.SetFlags(log.Ltime)

	if err := run(o); err != nil {
		log.Fatalf("ERROR: %v", err)
	}
}

func run(o options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	start := time.Now()

	cfg, err := loadConfig(o.envFile)
	if err != nil {
		return err
	}

	if err := ensureDatabase(ctx, cfg); err != nil {
		return err
	}
	conn, err := connect(ctx, cfg, cfg.Database)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if err := ensureLogTable(ctx, conn); err != nil {
		return err
	}

	if o.grantsOnly {
		return applyAndVerifyGrants(ctx, conn, cfg, schemaLive)
	}

	var rel release
	var mmdbPath string
	if o.localFile != "" {
		rel = release{Name: filepath.Base(o.localFile), Date: "local file"}
		mmdbPath, err = prepareLocalFile(ctx, o.localFile, o.dataDir)
		if err != nil {
			return err
		}
	} else {
		rel, err = fetchRelease(ctx, cfg)
		if err != nil {
			return err
		}
		loaded, err := lastLoaded(ctx, conn)
		if err != nil {
			return err
		}
		log.Printf("latest release: %s (%s, %s, %d networks)", rel.Name, rel.Date, humanBytes(rel.Size), rel.Rows)
		if loaded != "" {
			log.Printf("loaded release: %s", loaded)
		} else {
			log.Printf("loaded release: none")
		}
		upToDate := loaded == rel.SHA1
		if o.check {
			if upToDate {
				fmt.Println("up to date")
			} else {
				fmt.Println("update available")
			}
			return nil
		}
		if upToDate && !o.force {
			log.Printf("already up to date (use -force to reload); re-applying reader grants")
			return applyAndVerifyGrants(ctx, conn, cfg, schemaLive)
		}

		if err := checkEgress(ctx, cfg, rel, o.confirmOff); err != nil {
			return err
		}
		mmdbPath, err = downloadRelease(ctx, rel, o.dataDir)
		if err != nil {
			return err
		}
	}

	stats, err := loadMMDB(ctx, cfg, conn, mmdbPath)
	if err != nil {
		return err
	}
	if err := applyAndVerifyGrants(ctx, conn, cfg, schemaStaging); err != nil {
		return err
	}
	if err := swapIn(ctx, conn, o.keepPrevious); err != nil {
		return err
	}
	// Grant again on the live schema: belt and braces after the rename.
	if err := applyAndVerifyGrants(ctx, conn, cfg, schemaLive); err != nil {
		return err
	}
	if err := recordRefresh(ctx, conn, rel, stats, time.Since(start)); err != nil {
		return err
	}
	if err := smokeTest(ctx, conn); err != nil {
		return err
	}
	if !o.keepFiles && o.localFile == "" {
		cleanupDownloads(o.dataDir)
	}
	log.Printf("done in %s: %d networks, %d distinct location records", time.Since(start).Round(time.Second), stats.Networks, stats.Locations)
	return nil
}
