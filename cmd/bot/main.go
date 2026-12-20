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
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	typetube "github.com/playeon/TypeTube-Go"

	"musicbot/internal/assistant"
	botpkg "musicbot/internal/bot"
	"musicbot/internal/config"
	"musicbot/internal/music"
	"musicbot/internal/player"
	"musicbot/internal/stream"
)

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
	case "gotd", "rtmp":
		if cfg.TelegramAppID == 0 || cfg.TelegramAppHash == "" {
			report(false, "modo gotd exige TELEGRAM_APP_ID/TELEGRAM_APP_HASH")
		} else {
			phoneInfo := "telefone será pedido no terminal"
			if cfg.AssistantPhone != "" {
				phoneInfo = "telefone=" + cfg.AssistantPhone
			}
			modeLabel := "gotd/WebRTC"
			if cfg.AssistantMode == "rtmp" {
				modeLabel = "gotd/RTMP"
			}
			report(true, "assistant via %s (app_id=%d, sessão=%s, %s)", modeLabel, cfg.TelegramAppID, cfg.AssistantSession, phoneInfo)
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

	assistantCtx, cancelAssistant := context.WithCancel(context.Background())
	defer cancelAssistant()

	var voice player.VoiceSession
	if cfg.AssistantMode == "dryrun" {
		voice = assistant.NewDryRun(logger)
		logger.Warn("assistant em modo dryrun: comandos/fila/download funcionam, mas nada será ouvido no voice chat")
	} else {
		playbackMode := assistant.ModeWebRTC
		if cfg.AssistantMode == "rtmp" {
			playbackMode = assistant.ModeRTMP
		}
		gotdSession, err := assistant.NewGotd(assistant.GotdConfig{
			AppID:       cfg.TelegramAppID,
			AppHash:     cfg.TelegramAppHash,
			SessionFile: cfg.AssistantSession,
			Phone:       cfg.AssistantPhone,
			Mode:        playbackMode,
			FFmpegPath:  cfg.FFmpegPath,
			FFprobePath: cfg.FFprobePath,
		}, logger)
		if err != nil {
			return err
		}
		// VOICE_ENGINE picks who negotiates/transmits the call: gotd
		// (pion, pure Go, default) or ntgcalls (native, CGO build tag).
		// The assistant account stays gotd either way. A misconfigured
		// engine fails fast here instead of silently falling back.
		voice, err = assistant.NewVoiceSession(gotdSession, cfg.VoiceEngine, logger)
		if err != nil {
			return err
		}
		logger.Info("voice engine selecionado", "engine", cfg.VoiceEngine)
		// The FallenAPI cdnurl usually points at a Telegram channel
		// message; the assistant account downloads that media.
		musicSvc.WithTelegramDownloader(gotdSession)
		go func() {
			if err := gotdSession.Run(assistantCtx); err != nil && assistantCtx.Err() == nil {
				logger.Error("assistant gotd encerrado com erro", "error", err)
			}
		}()
	}

	botClient, err := gotgbot.NewBot(cfg.TelegramBotToken, nil)
	if err != nil {
		return fmt.Errorf("criar bot Telegram: %w", err)
	}

	var botSvc *botpkg.Service
	players := player.NewManager(player.Options{
		Preparer: musicSvc,
		Voice:    voice,
		Producer: producerAdapter{p: producer},
		Logger:   logger,
		Silence:  silence,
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
		WithOwnerClean(cfg.OwnerID, musicSvc.CleanCache)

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

	// Graceful-ish shutdown on SIGINT/SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logger.Info("sinal recebido, encerrando...", "signal", sig.String())
		players.Shutdown()
		cancelAssistant()
		time.Sleep(200 * time.Millisecond)
		_ = updater.Stop()
	}()

	if cfg.Mode == "webhook" {
		secret, serr := config.GenerateWebhookSecret()
		if serr != nil {
			return serr
		}
		webhookPath := "/telegram/webhook"
		if err := updater.StartWebhook(botClient, webhookPath, ext.WebhookOpts{
			ListenAddr:        fmt.Sprintf(":%d", cfg.Port),
			SecretToken:       secret,
			ReadHeaderTimeout: 10 * time.Second,
		}); err != nil {
			return fmt.Errorf("start webhook server: %w", err)
		}
		if err := updater.SetAllBotWebhooks(cfg.AppURL, &gotgbot.SetWebhookOpts{
			SecretToken:        secret,
			DropPendingUpdates: true,
			MaxConnections:     40,
			AllowedUpdates:     []string{"message", "callback_query"},
		}); err != nil {
			_ = updater.Stop()
			return fmt.Errorf("registrar webhook: %w", err)
		}
		logger.Info("music bot iniciado (webhook)", "bot", botClient.Username, "webhook_url", cfg.AppURL+webhookPath, "port", cfg.Port, "assistant_mode", cfg.AssistantMode, "typetube_transport", cfg.TypeTubeTransport)
	} else {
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
