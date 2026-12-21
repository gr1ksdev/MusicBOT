// MusicBot: Telegram group voice-chat music bot.
//
//   - gotgbot (Bot API) receives commands and inline-button clicks.
//   - FallenAPI (when FALLEN_API_KEY is set) is the primary provider:
//     searches YouTube by text, resolves Spotify/Apple/SoundCloud/etc.
//     links and downloads tracks. TypeTube-Go is the reserve provider.
//   - A dedicated assistant user account connected with gotd (MTProto)
//     joins the voice chat and speaks.
//
// Run with -check to validate credentials and local tools without serving.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	typetube "github.com/playeon/TypeTube-Go"

	"musicbot/internal/accounts"
	"musicbot/internal/admin"
	"musicbot/internal/assistant"
	botpkg "musicbot/internal/bot"
	"musicbot/internal/config"
	"musicbot/internal/music"
	"musicbot/internal/player"
	"musicbot/internal/stream"
)

// webhookPath is where Telegram POSTs updates (APP_URL + webhookPath).
const webhookPath = "/telegram/webhook"

// newHTTPMux builds the single public HTTP mux: admin miniapp (when
// adminHandler is non-nil) plus the Telegram webhook (webhook mode).
// The gotgbot handler prefix MUST be "/": AddWebhook stores the path
// without the leading slash ("telegram/webhook") and the handler
// looks up TrimPrefix(r.URL.Path, prefix) — with an empty prefix the
// lookup keeps the slash, never matches, and every update 404s.
func newHTTPMux(adminHandler http.Handler, updater *ext.Updater, webhook bool) *http.ServeMux {
	mux := http.NewServeMux()
	if adminHandler != nil {
		mux.Handle("/admin", adminHandler)
		mux.Handle("/admin/", adminHandler)
		mux.Handle("/api/admin/", adminHandler)
	}
	if webhook {
		mux.Handle(webhookPath, updater.GetHandlerFunc("/"))
	}
	return mux
}

// producerAdapter adapts stream.FFmpegProducer (concrete *Producer return)
// to player.ProducerFactory (FrameStream interface return).
type producerAdapter struct{ p *stream.FFmpegProducer }

func (a producerAdapter) Start(ctx context.Context, path string, offset time.Duration) (player.FrameStream, error) {
	return a.p.Start(ctx, path, offset)
}

func main() {
	checkOnly := flag.Bool("check", false, "validate configuration/credentials and exit")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config inválida", "error", err)
		os.Exit(1)
	}

	if *checkOnly {
		os.Exit(runCheck(cfg, logger))
	}

	if err := run(cfg, logger); err != nil {
		logger.Error("bot encerrado com erro", "error", err)
		os.Exit(1)
	}
}

func runCheck(cfg *config.Config, logger *slog.Logger) int {
	problems := 0
	report := func(ok bool, format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if ok {
			fmt.Printf("OK   %s\n", msg)
		} else {
			fmt.Printf("FAIL %s\n", msg)
			problems++
		}
	}

	// Telegram bot token (validates via getMe inside NewBot).
	if cfg.TelegramBotToken == "" {
		report(false, "TELEGRAM_BOT_TOKEN não definido")
	} else if b, err := gotgbot.NewBot(cfg.TelegramBotToken, nil); err != nil {
		report(false, "TELEGRAM_BOT_TOKEN inválido: %v", err)
	} else {
		report(true, "bot Telegram @%s", b.Username)
		if cfg.Mode == "webhook" {
			report(true, "modo webhook APP_URL=%s PORT=%d (secret gerado a cada boot)", cfg.AppURL, cfg.Port)
			if info, werr := b.GetWebhookInfo(nil); werr != nil {
				report(false, "getWebhookInfo falhou: %v", werr)
			} else {
				report(true, "webhook atual: url=%q pendentes=%d", info.Url, info.PendingUpdateCount)
			}
		} else {
			report(true, "modo polling")
		}
	}

	// TypeTube.
	if cfg.TypeTubeAPIKey == "" {
		report(false, "TYPETUBE_API_KEY não definida (pegue uma gratuita com @TypeTubeBot)")
	} else {
		client := typetube.NewClient(typetube.ClientOptions{
			APIKey:    cfg.TypeTubeAPIKey,
			Transport: cfg.TypeTubeTransport,
			TimeoutMs: cfg.TypeTubeTimeoutMs,
		})
		defer client.Close()
		if quota, err := client.Quota(); err != nil {
			report(false, "TypeTube Quota() falhou: %v", err)
		} else {
			report(true, "TypeTube quota: %v", quota)
		}
	}

	// FallenAPI (primary provider, optional). No health endpoint is
	// known, so -check only reports configuration — it never spends
	// quota nor prints the key.
	if cfg.FallenAPIKey == "" {
		fmt.Println("WARN FallenAPI não configurada (FALLEN_API_KEY vazia; pegue uma com @FallenApiBot /apikey): usando só TypeTube")
	} else {
		report(true, "FallenAPI configurada como provedor principal (base=%s timeout=%dms; chave não exibida)", cfg.FallenAPIURL, cfg.FallenTimeoutMs)
	}

	if cfg.AppURL != "" && cfg.OwnerID != 0 {
		report(true, "painel admin (miniapp) em %s/admin (só OWNER_ID)", cfg.AppURL)
	} else {
		fmt.Println("WARN painel admin desligado: defina APP_URL (HTTPS público) e OWNER_ID para usar /admin")
	}

	// Local tools.
	if path, err := exec.LookPath(cfg.FFmpegPath); err != nil {
		report(false, "ffmpeg não encontrado (FFMPEG_PATH=%q): %v", cfg.FFmpegPath, err)
	} else {
		report(true, "ffmpeg em %s", path)
	}
	if path, err := exec.LookPath(cfg.FFprobePath); err != nil {
		fmt.Printf("WARN ffprobe não encontrado (FFPROBE_PATH=%q): %v (validação/stream-copy desativados)\n", cfg.FFprobePath, err)
	} else {
		report(true, "ffprobe em %s", path)
	}

	// Assistant account.
	switch cfg.AssistantMode {
	case "gotd":
		if cfg.TelegramAppID == 0 || cfg.TelegramAppHash == "" {
			report(false, "modo gotd exige TELEGRAM_APP_ID/TELEGRAM_APP_HASH")
		} else {
			phoneInfo := "telefone será pedido no terminal"
			if cfg.AssistantPhone != "" {
				phoneInfo = "telefone=" + cfg.AssistantPhone
			}
			report(true, "assistant via gotd/WebRTC (app_id=%d, sessão=%s, %s)", cfg.TelegramAppID, cfg.AssistantSession, phoneInfo)
		}
	case "dryrun":
		fmt.Println("WARN assistant em modo dryrun: nenhum áudio real será enviado ao voice chat")
	}

	if problems > 0 {
		fmt.Printf("\n%d problema(s) encontrado(s).\n", problems)
		return 1
	}
	fmt.Println("\nTudo certo.")
	return 0
}

func run(cfg *config.Config, logger *slog.Logger) error {
	if err := cfg.ValidateRun(); err != nil {
		return err
	}
	if _, err := exec.LookPath(cfg.FFmpegPath); err != nil {
		return fmt.Errorf("ffmpeg não encontrado (%q): instale o ffmpeg com libopus ou ajuste FFMPEG_PATH: %w", cfg.FFmpegPath, err)
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		return err
	}
	if dir := filepath.Dir(cfg.AssistantSession); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}

	ttClient := typetube.NewClient(typetube.ClientOptions{
		APIKey:              cfg.TypeTubeAPIKey,
		Transport:           cfg.TypeTubeTransport,
		TimeoutMs:           cfg.TypeTubeTimeoutMs,
		RetryOn429:          true,
		MaxRateLimitRetries: 2,
	})
	defer ttClient.Close()

	musicSvc := music.NewService(ttClient, cfg.CacheDir, cfg.FFprobePath, cfg.DownloadWorkers, logger).
		WithFallen(music.NewFallenClient(cfg.FallenAPIURL, cfg.FallenAPIKey, time.Duration(cfg.FallenTimeoutMs)*time.Millisecond)).
		WithCacheLimit(cfg.CacheMaxMB)
	producer := stream.NewFFmpegProducer(cfg.FFmpegPath, cfg.FFprobePath, cfg.OpusBitrate)
	silence := stream.SilenceFrame(context.Background(), cfg.FFmpegPath)

	_, cancelAssistant := context.WithCancel(context.Background())
	defer cancelAssistant()

	botClient, err := gotgbot.NewBot(cfg.TelegramBotToken, nil)
	if err != nil {
		return fmt.Errorf("criar bot Telegram: %w", err)
	}

	var voice player.VoiceSession
	var voicePool player.VoicePool
	var pool *accounts.Pool
	if cfg.AssistantMode == "dryrun" {
		voice = assistant.NewDryRun(logger)
		logger.Warn("assistant em modo dryrun: comandos/fila/download funcionam, mas nada será ouvido no voice chat")
	} else {
		// Pool of assistant accounts: each group takes a free account
		// (one call per account, several groups at once). The legacy
		// .env account (ASSISTANT_SESSION_FILE/PHONE) is migrated into
		// the pool in place; more accounts are added/removed from the
		// owner admin miniapp (/admin). VOICE_ENGINE picks who
		// negotiates/transmits each call: gotd (pion, pure Go,
		// default) or ntgcalls (native, CGO build tag); accounts stay
		// gotd either way and a misconfigured engine fails fast.
		var err error
		pool, err = accounts.NewPool(accounts.Config{
			Dir:               cfg.AccountsDir,
			AppID:             cfg.TelegramAppID,
			AppHash:           cfg.TelegramAppHash,
			VoiceEngine:       cfg.VoiceEngine,
			FFmpegPath:        cfg.FFmpegPath,
			FFprobePath:       cfg.FFprobePath,
			LegacySessionFile: cfg.AssistantSession,
			LegacyPhone:       cfg.AssistantPhone,
			Logger:            logger,
			// Lets an assistant account enter a group it is not in
			// yet via a bot-created invite link (bot must be admin
			// with can_invite_users; otherwise the group is told).
			InviteHelper: botpkg.NewInviteHelper(botClient, logger),
		})
		if err != nil {
			return err
		}
		defer pool.Shutdown()
		voicePool = pool
		logger.Info("voice engine selecionado", "engine", cfg.VoiceEngine, "accounts_dir", cfg.AccountsDir)
		// The FallenAPI cdnurl usually points at a Telegram channel
		// message; any ready assistant account downloads that media.
		musicSvc.WithTelegramDownloader(pool)
	}

	var botSvc *botpkg.Service
	players := player.NewManager(player.Options{
		IdleTimeout: time.Duration(cfg.IdleLeaveSeconds) * time.Second,
		Preparer:    musicSvc,
		Voice:       voice,
		VoicePool:   voicePool,
		Producer:    producerAdapter{p: producer},
		Logger:      logger,
		Silence:     silence,
		OnUpdate: func(snap player.Snapshot) {
			if botSvc != nil {
				botSvc.OnSnapshot(snap)
			}
		},
	})
	defer players.Shutdown()
	// Cache eviction must never delete the playing/next track.
	musicSvc.WithProtectedPaths(players.ProtectedCachePaths)
	musicSvc.CleanupCacheAsync() // startup pass, off the play path
	botSvc = botpkg.New(botClient, players, logger, cfg.CacheDir, cfg.FFmpegPath).
		WithOwnerClean(cfg.OwnerID, musicSvc.CleanCache).
		WithAdminApp(cfg.OwnerID, cfg.AppURL)

	dispatcher := ext.NewDispatcher(&ext.DispatcherOpts{
		Error: func(b *gotgbot.Bot, ctx *ext.Context, err error) ext.DispatcherAction {
			logger.Error("erro em handler", "error", err)
			return ext.DispatcherActionNoop
		},
		MaxRoutines: ext.DefaultMaxRoutines,
		Logger:      logger,
	})
	botSvc.Register(dispatcher)
	updater := ext.NewUpdater(dispatcher, &ext.UpdaterOpts{Logger: logger})

	// One HTTP server for everything public: the Telegram webhook
	// (webhook mode) and the owner admin miniapp (/admin +
	// /api/admin/*, whenever APP_URL is set — including polling
	// mode, where the server exists only for the miniapp). APP_URL
	// is the public HTTPS base behind the proxy/tunnel; PORT is the
	// internal listen port.
	var httpServer *http.Server
	if cfg.Mode == "webhook" || cfg.AppURL != "" {
		var adminHandler http.Handler
		if cfg.AppURL != "" {
			adminHandler = admin.New(admin.Config{
				BotToken: cfg.TelegramBotToken,
				OwnerID:  cfg.OwnerID,
				Accounts: adminAccounts{pool: pool},
				Cache:    adminCache{svc: musicSvc},
				Calls:    adminCalls{players: players},
				Logger:   logger,
			})
			if cfg.OwnerID == 0 {
				logger.Warn("painel admin servido mas OWNER_ID vazio: API nega todo mundo; defina OWNER_ID no .env")
			} else {
				logger.Info("painel admin (miniapp) ativo", "url", cfg.AppURL+"/admin")
			}
		}
		if cfg.Mode == "webhook" {
			secret, serr := config.GenerateWebhookSecret()
			if serr != nil {
				return serr
			}
			if err := updater.AddWebhook(botClient, webhookPath, &ext.AddWebhookOpts{SecretToken: secret}); err != nil {
				return fmt.Errorf("preparar webhook: %w", err)
			}
			mux := newHTTPMux(adminHandler, updater, true)
			httpServer = &http.Server{
				Addr:              fmt.Sprintf(":%d", cfg.Port),
				Handler:           mux,
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					logger.Error("servidor HTTP encerrado com erro", "error", err)
				}
			}()
			if err := updater.SetAllBotWebhooks(cfg.AppURL, &gotgbot.SetWebhookOpts{
				SecretToken:        secret,
				DropPendingUpdates: true,
				MaxConnections:     40,
				AllowedUpdates:     []string{"message", "callback_query"},
			}); err != nil {
				_ = httpServer.Close()
				_ = updater.Stop()
				return fmt.Errorf("registrar webhook: %w", err)
			}
			logger.Info("music bot iniciado (webhook)", "bot", botClient.Username, "webhook_url", cfg.AppURL+webhookPath, "port", cfg.Port, "assistant_mode", cfg.AssistantMode, "typetube_transport", cfg.TypeTubeTransport)
		} else {
			httpServer = &http.Server{
				Addr:              fmt.Sprintf(":%d", cfg.Port),
				Handler:           newHTTPMux(adminHandler, updater, false),
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					logger.Error("servidor HTTP (admin) encerrado com erro", "error", err)
				}
			}()
			logger.Info("servidor do painel admin ativo (polling)", "port", cfg.Port, "admin_url", cfg.AppURL+"/admin")
		}
	}
	if httpServer != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(shutdownCtx)
		}()
	}

	// Graceful-ish shutdown on SIGINT/SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logger.Info("sinal recebido, encerrando...", "signal", sig.String())
		players.Shutdown()
		cancelAssistant()
		if httpServer != nil {
			_ = httpServer.Close()
		}
		time.Sleep(200 * time.Millisecond)
		_ = updater.Stop()
	}()

	if cfg.Mode != "webhook" {
		err = updater.StartPolling(botClient, &ext.PollingOpts{
			DropPendingUpdates: true,
			GetUpdatesOpts: &gotgbot.GetUpdatesOpts{
				Timeout: 9,
				RequestOpts: &gotgbot.RequestOpts{
					Timeout: 10 * time.Second,
				},
			},
		})
		if err != nil {
			return fmt.Errorf("start polling: %w", err)
		}
		logger.Info("music bot iniciado (polling)", "bot", botClient.Username, "assistant_mode", cfg.AssistantMode, "typetube_transport", cfg.TypeTubeTransport)
	}

	updater.Idle()
	logger.Info("music bot parado")
	return nil
}
