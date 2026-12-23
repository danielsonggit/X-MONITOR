package app

import (
	"fmt"

	"github.com/sudoHG/x-monitor/internal/adapters/filelock"
	"github.com/sudoHG/x-monitor/internal/adapters/fxtwitter"
	"github.com/sudoHG/x-monitor/internal/adapters/grok"
	"github.com/sudoHG/x-monitor/internal/adapters/sqlite"
	"github.com/sudoHG/x-monitor/internal/adapters/telegram"
	"github.com/sudoHG/x-monitor/internal/application/delivery"
	"github.com/sudoHG/x-monitor/internal/application/monitor"
	"github.com/sudoHG/x-monitor/internal/infrastructure/config"
	"github.com/sudoHG/x-monitor/internal/infrastructure/logging"
	"github.com/sudoHG/x-monitor/internal/ports"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

var Core = fx.Options(
	config.Module,
	logging.Module,
	sqlite.Module,
	filelock.Module,
	fx.Provide(provideSearcher),
	telegram.Module,
	delivery.Module,
	monitor.Module,
)

var Storage = fx.Options(
	config.Module,
	logging.Module,
	sqlite.Module,
)

func provideSearcher(cfg config.Config, logger *zap.Logger) (ports.Searcher, error) {
	switch cfg.Monitor.Provider {
	case "fxtwitter":
		return fxtwitter.New(cfg, logger)
	case "grok":
		return grok.New(cfg, logger)
	default:
		return nil, fmt.Errorf("unsupported monitor provider %q", cfg.Monitor.Provider)
	}
}
