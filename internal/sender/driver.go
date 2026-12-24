package sender

import (
	"context"
	"time"

	"github.com/sendplane/sendplane/store"
)

// driver hands messages over for one store.TransportKind (ADR-0020). It covers
// what differs between an SMTP relay and a provider API; everything around it
// (rendering, rate limits, retries, the transport circuit) is the same for
// every kind and stays in Sender.send, which calls the methods in the order
// encode, open, send, release.
type driver interface {
	// encode builds the wire form of a message without any I/O. An error is
	// permanent: the same message fails the same way on every retry.
	encode(in messageInput) (encoded, error)
	// open takes the capacity for one message, waiting while the transport's
	// MaxConns are in use. secret is the decrypted store.Transport.Password.
	// The session must be released.
	open(ctx context.Context, tr *store.Transport, secret string) (session, error)
	// closeTransport drops what is kept open for a transport that was marked
	// unhealthy.
	closeTransport(id string)
	// close is called once, after the last session was released.
	close()
}

// prober is implemented by a driver that can test a transport without sending
// a message. For a driver that cannot, the first delivery after the unhealthy
// window is the test.
type prober interface {
	probe(ctx context.Context, tr *store.Transport, secret string) error
}

// session is the capacity to send one message.
type session interface {
	// send hands the message over. Classify turns the error into an error
	// class; nil means the message was accepted and must not be sent again.
	send(ctx context.Context, env envelope, wire []byte) (receipt, error)
	// release gives the capacity back. The classified outcome tells a driver
	// whether what the session held is still usable.
	release(f Failure)
}

// encoded is a message in a driver's wire form.
type encoded struct {
	wire []byte
	// messageID is the Message-ID the wire form carries, without angle
	// brackets. Empty when the service assigns one.
	messageID string
}

// envelope is what a hand-over needs besides the message.
type envelope struct {
	deliveryID string
	// returnPath is the envelope sender (VERP). A service that controls the
	// Return-Path itself ignores it.
	returnPath string
	rcpt       string
}

// receipt is what the service said about an accepted message.
type receipt struct {
	// messageID is the Message-ID the service assigned, without angle
	// brackets. Empty when the one from encode stands, or none is known.
	messageID string
}

// smtpDriver is the driver of store.TransportSMTP: a MIME message on a pooled
// connection.
type smtpDriver struct {
	pool        *Pool
	sendTimeout time.Duration
}

func (d *smtpDriver) encode(in messageInput) (encoded, error) {
	raw, err := buildMessage(in)
	if err != nil {
		return encoded{}, err
	}
	return encoded{wire: raw, messageID: in.messageID}, nil
}

func (d *smtpDriver) open(ctx context.Context, tr *store.Transport, secret string) (session, error) {
	conn, err := d.pool.Get(ctx, tr, secret)
	if err != nil {
		return nil, err
	}
	return &smtpSession{d: d, conn: conn}, nil
}

// probe is a real connection: dial, EHLO, AUTH.
func (d *smtpDriver) probe(ctx context.Context, tr *store.Transport, secret string) error {
	conn, err := d.pool.Get(ctx, tr, secret)
	if err != nil {
		return err
	}
	d.pool.Put(conn, true)
	return nil
}

func (d *smtpDriver) closeTransport(id string) { d.pool.CloseTransport(id) }

func (d *smtpDriver) close() { d.pool.Close() }

type smtpSession struct {
	d    *smtpDriver
	conn *Conn
}

// send does not take the context to the connection: a message that is being
// transferred is finished even while the sender shuts down.
func (s *smtpSession) send(_ context.Context, env envelope, wire []byte) (receipt, error) {
	return receipt{}, s.conn.Send(env.returnPath, []string{env.rcpt}, wire, s.d.sendTimeout)
}

func (s *smtpSession) release(f Failure) { s.d.pool.Put(s.conn, Reusable(f)) }
