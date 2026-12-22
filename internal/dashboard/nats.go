package dashboard

import (
	"context"
	"errors"
	"time"

	"github.com/johan-st/phos/jetstream"
	"github.com/nats-io/nats.go"
)

func (s *dashboardStore) followNATS(cfg Config) error {
	url := cfg.NATSURL
	if url == "" {
		url = nats.DefaultURL
	}
	options := []nats.Option{nats.Name("phos dashboard"), nats.Timeout(5 * time.Second), nats.MaxReconnects(-1),
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) { s.record(errors.New("JetStream connection error")) }),
		nats.DisconnectErrHandler(func(*nats.Conn, error) { s.record(errors.New("JetStream disconnected")) }),
		nats.ReconnectHandler(func(*nats.Conn) { s.record(nil) })}
	if cfg.NATSCreds != "" {
		options = append(options, nats.UserCredentials(cfg.NATSCreds))
	}
	nc, err := nats.Connect(url, options...)
	if err != nil {
		return errors.New("cannot connect to JetStream, check PHOS_NATS_URL and PHOS_NATS_CREDS")
	}
	startup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := jetstream.NewConsumer(startup, nc, cfg.Storage.Archive, s.backend)
	if err != nil {
		nc.Close()
		return err
	}
	s.consumer = c
	s.setNotice("Following JetStream")
	ctx, stop := context.WithCancel(context.Background())
	s.cancel = stop
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer nc.Close()
		defer c.Close()
		if err := c.Run(ctx); err != nil && ctx.Err() == nil {
			s.record(err)
		}
	}()
	return nil
}
