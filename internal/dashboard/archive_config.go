package dashboard

import (
	"errors"
	"flag"
)

// ArchiveFlags deliberately keeps credentials out of flag defaults and help text.
func ArchiveFlags(fs *flag.FlagSet, getenv func(string) string) *ArchiveConfig {
	cfg := ArchiveConfig{Driver: getenv("PHOS_STORE"), Archive: getenv("PHOS_ARCHIVE"), DSN: getenv("PHOS_POSTGRES_DSN")}
	if cfg.Driver == "" {
		cfg.Driver = "sqlite"
	}
	if cfg.Archive == "" {
		cfg.Archive = "default"
	}
	fs.StringVar(&cfg.Driver, "store", cfg.Driver, "archive driver: sqlite or postgres (PHOS_STORE, PHOS_POSTGRES_DSN)")
	fs.StringVar(&cfg.Archive, "archive", cfg.Archive, "PostgreSQL and JetStream archive name (PHOS_ARCHIVE)")
	return &cfg
}

func (c ArchiveConfig) Validate() error {
	switch c.Driver {
	case "sqlite", "":
	case "postgres":
		if c.DSN == "" {
			return errors.New("PHOS_POSTGRES_DSN is required for postgres")
		}
	default:
		return errors.New("--store must be sqlite or postgres")
	}
	if c.Archive == "" {
		return errors.New("empty archive name")
	}
	return nil
}
