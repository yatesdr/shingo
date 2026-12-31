package notify

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// smtpTimeout bounds one alert's whole conversation with the mail server: the
// dial and every exchange after it. A server that accepts and never answers
// gives up the sender's goroutine after this, not never.
const smtpTimeout = 30 * time.Second

func dialSMTP(addr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, smtpTimeout)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("deadline %s: %w", addr, err)
	}
	return conn, nil
}

func PlainSend(addr, user, password, from string, to []string, subject, body string, opts ...SendOption) error {
	conn, err := dialSMTP(addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, hostOnly(addr))
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	if user != "" {
		if err = client.Auth(smtp.PlainAuth("", user, password, hostOnly(addr))); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	msg := formatMessage(from, to, subject, body, opts...)
	if err = client.Mail(from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, r := range to {
		if err = client.Rcpt(r); err != nil {
			return fmt.Errorf("smtp rcpt %s: %w", r, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err = fmt.Fprint(w, msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err = w.Close(); err != nil {
		return fmt.Errorf("smtp close: %w", err)
	}
	return client.Quit()
}

func TLSSend(addr, user, password, from string, to []string, subject, body string, opts ...SendOption) error {
	conn, err := dialSMTP(addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, hostOnly(addr))
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	server := &tls.Config{ServerName: hostOnly(addr), InsecureSkipVerify: true}
	if err = client.StartTLS(server); err != nil {
		return fmt.Errorf("starttls: %w", err)
	}

	if user != "" {
		if err = client.Auth(smtp.PlainAuth("", user, password, hostOnly(addr))); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	msg := formatMessage(from, to, subject, body, opts...)
	if err = client.Mail(from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, r := range to {
		if err = client.Rcpt(r); err != nil {
			return fmt.Errorf("smtp rcpt %s: %w", r, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err = fmt.Fprint(w, msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err = w.Close(); err != nil {
		return fmt.Errorf("smtp close: %w", err)
	}
	return client.Quit()
}

type sendOptions struct {
	messageID  string
	inReplyTo  string
	references string
}

type SendOption func(*sendOptions)

func WithMessageID(id string) SendOption {
	return func(o *sendOptions) { o.messageID = id }
}

func WithInReplyTo(id string) SendOption {
	return func(o *sendOptions) { o.inReplyTo = id }
}

func WithReferences(id string) SendOption {
	return func(o *sendOptions) { o.references = id }
}

func GenerateMessageID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	ts := time.Now().Format("20060102-150405")
	return fmt.Sprintf("<%s-%s-%s@shingo>", prefix, ts, hex.EncodeToString(b))
}

func formatMessage(from string, to []string, subject, body string, opts ...SendOption) string {
	var o sendOptions
	for _, fn := range opts {
		fn(&o)
	}

	rfcFrom := from
	if _, err := mail.ParseAddress(from); err != nil {
		rfcFrom = fmt.Sprintf("<%s>", from)
	}
	var msg strings.Builder
	msg.WriteString(fmt.Sprintf("From: %s\r\n", rfcFrom))
	msg.WriteString(fmt.Sprintf("To: %s\r\n", to[0]))
	if len(to) > 1 {
		for _, r := range to[1:] {
			msg.WriteString(fmt.Sprintf("To: %s\r\n", r))
		}
	}
	if o.messageID != "" {
		msg.WriteString(fmt.Sprintf("Message-ID: %s\r\n", o.messageID))
	}
	if o.inReplyTo != "" {
		msg.WriteString(fmt.Sprintf("In-Reply-To: %s\r\n", o.inReplyTo))
	}
	if o.references != "" {
		msg.WriteString(fmt.Sprintf("References: %s\r\n", o.references))
	}
	msg.WriteString(fmt.Sprintf("Subject: %s\r\n", subject))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
	msg.WriteString("\r\n")
	msg.WriteString(body)
	return msg.String()
}

func hostOnly(addr string) string {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return h
}
