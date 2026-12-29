package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"log"
	"net/http"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"otapp/internal/apple"
	"otapp/internal/config"
	"otapp/internal/db"
	"otapp/internal/handler"
	"otapp/internal/qrcode"
	"otapp/internal/signer"
)

//go:embed web/*.html
var webFS embed.FS

//go:embed assets/NotoSansSC-Regular.ttf
var regularFontTTF []byte

//go:embed assets/NotoSansSC-Bold.ttf
var boldFontTTF []byte

func main() {
	// Keep Go runtime heap compact to fit single-host <50MB target.
	debug.SetMemoryLimit(40 << 20)

	listenFlag := flag.String("listen", "", "HTTP listen address (default :8188)")
	dataFlag := flag.String("data", "", "SQLite & package data directory (default ./data)")
	flag.Parse()

	cfg, err := config.New(*dataFlag)
	if err != nil {
		log.Fatalf("init config: %v", err)
	}

	if err := qrcode.InitFonts(regularFontTTF, boldFontTTF); err != nil {
		log.Fatalf("init embedded fonts: %v", err)
	}

	store, err := db.Open(cfg.DBPath())
	if err != nil {
		log.Fatalf("open sqlite db: %v", err)
	}
	defer store.Close()

	if err := cfg.SyncWithStore(store); err != nil {
		log.Fatalf("sync sqlite settings: %v", err)
	}
	if *listenFlag != "" {
		cfg.Update(func(c *config.Config) {
			c.Server.Listen = strings.TrimSpace(*listenFlag)
		})
	}

	handler.CleanStaleUploads(cfg.Snapshot().Paths.DataDir)
	ascClient := apple.NewClient(cfg)
	sigMgr := signer.NewManager(cfg, store, ascClient)

	srvHandler, err := handler.NewServer(cfg, store, sigMgr, webFS)
	if err != nil {
		log.Fatalf("init http handler: %v", err)
	}

	// Background signed IPA cache cleaner & rolling SQLite backup
	stopClean := make(chan struct{})
	var background sync.WaitGroup
	background.Add(2)
	go func() {
		defer background.Done()
		runMaintenance := func(backupOnStart bool) {
			days := cfg.Snapshot().Cleanup.SignedCacheDays
			if n := sigMgr.CleanExpiredSignedCache(days); n > 0 {
				log.Printf("[cleanup] removed %d expired signed IPA(s)", n)
			}
			if backupOnStart {
				if err := store.RotateBackup(cfg.BackupsDir()); err != nil {
					log.Printf("[backup] rotate sqlite backup failed: %v", err)
				}
			}
		}
		needInitBackup := false
		if baks := store.ListBackups(cfg.BackupsDir()); len(baks) > 1 && !baks[1].Exists {
			needInitBackup = true
		}
		runMaintenance(needInitBackup)

		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				runMaintenance(true)
			case <-stopClean:
				return
			}
		}
	}()

	snap := cfg.Snapshot()
	httpServer := &http.Server{
		Addr:              snap.Server.Listen,
		Handler:           srvHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	signals, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() { defer background.Done(); srvHandler.SyncDevices(stopClean) }()
	log.Printf("OTApp server listening on %s (data=%s, domain=%s)", snap.Server.Listen, snap.Paths.DataDir, snap.Server.Domain)
	if setupCode := srvHandler.AdminSetupCode(); setupCode != "" {
		log.Printf("[setup] 请打开 /admin 设置管理员账号和密码。初始化码 %s", setupCode)
	}
	if snap.Server.Domain == "" || strings.Contains(snap.Server.Domain, "localhost") || strings.Contains(snap.Server.Domain, "127.0.0.1") {
		log.Println("[INFO] Android 和 Windows 可使用当前地址下载。iOS OTA 安装请在后台「系统设置」中配置公网 HTTPS 域名")
	}
	serveErr := make(chan error, 1)
	go func() {
		if snap.Server.TLSCert != "" && snap.Server.TLSKey != "" {
			serveErr <- httpServer.ListenAndServeTLS(snap.Server.TLSCert, snap.Server.TLSKey)
		} else {
			serveErr <- httpServer.ListenAndServe()
		}
	}()
	select {
	case err = <-serveErr:
	case <-signals.Done():
		stop()
	}
	close(stopClean)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if shutdownErr := httpServer.Shutdown(ctx); shutdownErr != nil {
		log.Printf("HTTP shutdown: %v", shutdownErr)
		_ = httpServer.Close()
	}
	srvHandler.Drain()
	sigMgr.Shutdown(ctx)
	background.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server failed: %v", err)
	}
}
