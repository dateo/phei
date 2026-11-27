package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

func (e Endpoint) addr() string { return net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) }

// send hands one mail to the SMTP server.
func (d *Driver) send(ctx context.Context, to string, msg []byte) error {
	e := d.cfg.SMTP
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", e.addr())
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var c *smtp.Client
	switch e.Security {
	case "tls":
		c = smtp.NewClient(tls.Client(conn, &tls.Config{ServerName: e.Host}))
	case "starttls":
		if c, err = smtp.NewClientStartTLS(conn, &tls.Config{ServerName: e.Host}); err != nil {
			conn.Close()
			return fmt.Errorf("smtp: %w", err)
		}
	default:
		c = smtp.NewClient(conn)
	}
	defer c.Close()
	if e.Username != "" {
		if err := c.Auth(sasl.NewPlainClient("", e.Username, e.Password)); err != nil {
			return fmt.Errorf("smtp: %w", err)
		}
	}
	if err := c.SendMail(d.from.Address, []string{to}, bytes.NewReader(msg)); err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	return c.Quit()
}

// watch logs in to the mailbox and handles new mail until the connection
// breaks or ctx ends. It calls ready once logged in.
func (d *Driver) watch(ctx context.Context, ready func()) error {
	e := d.cfg.IMAP
	news := make(chan struct{}, 1)
	opts := &imapclient.Options{
		TLSConfig: &tls.Config{ServerName: e.Host},
		Dialer:    &net.Dialer{Timeout: 30 * time.Second},
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(m *imapclient.UnilateralDataMailbox) {
				if m.NumMessages != nil {
					select {
					case news <- struct{}{}:
					default:
					}
				}
			},
		},
	}
	var c *imapclient.Client
	var err error
	switch e.Security {
	case "tls":
		c, err = imapclient.DialTLS(e.addr(), opts)
	case "starttls":
		c, err = imapclient.DialStartTLS(e.addr(), opts)
	default:
		c, err = imapclient.DialInsecure(e.addr(), opts)
	}
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if err := c.Login(e.Username, e.Password).Wait(); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	if _, err := c.Select(e.Mailbox, nil).Wait(); err != nil {
		return fmt.Errorf("select %s: %w", e.Mailbox, err)
	}
	ready()
	idle := c.Caps().Has(imap.CapIdle)
	var last imap.UID
	for {
		if last, err = d.fetchNew(ctx, c, last); err != nil {
			return err
		}
		if err := d.waitForMail(ctx, c, idle, news); err != nil {
			return err
		}
	}
}

// fetchNew handles the unread mail after UID last, and returns the
// highest UID it saw.
func (d *Driver) fetchNew(ctx context.Context, c *imapclient.Client, last imap.UID) (imap.UID, error) {
	criteria := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}
	if last > 0 {
		criteria.UID = []imap.UIDSet{{{Start: last + 1, Stop: 0}}}
	}
	found, err := c.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return last, fmt.Errorf("search: %w", err)
	}
	for _, uid := range found.AllUIDs() {
		if uid <= last {
			continue // "last+1:*" includes the last mail when nothing is newer
		}
		raw, err := fetchRaw(c, uid)
		if err != nil {
			return last, err
		}
		last = uid
		in, err := parseIncoming(bytes.NewReader(raw))
		if err != nil {
			continue // not a mail phei can read, so not one it sent for
		}
		if d.handle(ctx, in) {
			seen := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}, Silent: true}
			if err := c.Store(imap.UIDSetNum(uid), seen, nil).Close(); err != nil {
				return last, fmt.Errorf("mark read: %w", err)
			}
		}
	}
	return last, ctx.Err()
}

func fetchRaw(c *imapclient.Client, uid imap.UID) ([]byte, error) {
	section := &imap.FetchItemBodySection{Peek: true}
	cmd := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	defer cmd.Close()
	var raw []byte
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		for item := msg.Next(); item != nil; item = msg.Next() {
			if body, ok := item.(imapclient.FetchItemDataBodySection); ok && raw == nil {
				b, err := io.ReadAll(io.LimitReader(body.Literal, 25<<20))
				if err != nil {
					return nil, fmt.Errorf("fetch: %w", err)
				}
				raw = b
			}
		}
	}
	if err := cmd.Close(); err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if raw == nil {
		return nil, errors.New("fetch: no body")
	}
	return raw, nil
}

// waitForMail returns when new mail may have come: told by IDLE, or after
// the poll interval.
func (d *Driver) waitForMail(ctx context.Context, c *imapclient.Client, idle bool, news <-chan struct{}) error {
	if !idle {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.Closed():
			return errors.New("connection closed")
		case <-time.After(d.poll):
			return c.Noop().Wait()
		}
	}
	cmd, err := c.Idle()
	if err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	// Servers drop IDLE after 30 minutes; start it anew before.
	renew := time.NewTimer(25 * time.Minute)
	defer renew.Stop()
	select {
	case <-ctx.Done():
	case <-c.Closed():
		return errors.New("connection closed")
	case <-news:
	case <-renew.C:
	}
	if err := cmd.Close(); err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	return ctx.Err()
}
