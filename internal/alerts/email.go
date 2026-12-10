package alerts

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// Email delivers alerts over SMTP with opportunistic STARTTLS.
//
// Every dial and every read is bounded: smtp.SendMail dials with no timeout at
// all, so a firewall that accepts the connection and then stalls used to hang the
// dispatcher tick forever. The deadline is on the connection, which bounds the
// greeting, the TLS handshake, AUTH and the DATA write as one budget.
type Email struct {
	Cfg Channel
}

// smtpTimeout bounds one whole SMTP exchange. A weekly digest is rendered
// compactly for this reason: a body that takes longer than ten seconds to push
// is a body that fails every week.
const smtpTimeout = 10 * time.Second

func (e *Email) Send(title, body string) error {
	to := e.Cfg.To
	if len(to) == 0 {
		return fmt.Errorf("smtp: no recipients configured")
	}
	msg := e.headers(sanitizeHeader(title), to)
	msg += "Content-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"
	return e.deliver(msg, to)
}

// SendMultipart delivers one multipart/alternative message: the plain part for a
// text client, the HTML part for everyone else. overrideTo replaces the channel's
// own recipient list (the digest settings may name a different audience).
func (e *Email) SendMultipart(subject, plainBody, htmlBody string, overrideTo []string) error {
	to := overrideTo
	if len(to) == 0 {
		to = e.Cfg.To
	}
	if len(to) == 0 {
		return fmt.Errorf("smtp: no recipients configured")
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	plain, err := w.CreatePart(textPart("plain"))
	if err != nil {
		return fmt.Errorf("smtp: plain part: %w", err)
	}
	if err := writeQuotedPrintable(plain, plainBody); err != nil {
		return err
	}
	htmlPart, err := w.CreatePart(textPart("html"))
	if err != nil {
		return fmt.Errorf("smtp: html part: %w", err)
	}
	if err := writeQuotedPrintable(htmlPart, htmlBody); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp: close multipart: %w", err)
	}

	msg := e.headers(sanitizeHeader(subject), to)
	msg += "MIME-Version: 1.0\r\n"
	msg += "Content-Type: multipart/alternative; boundary=\"" + w.Boundary() + "\"\r\n\r\n"
	msg += body.String()
	return e.deliver(msg, to)
}

// headers renders the envelope headers every message shares. Every value is
// sanitized first: a CR or LF in a subject or address is an SMTP header break,
// which is how a digest becomes an open relay for one crafted org name.
func (e *Email) headers(subject string, to []string) string {
	return "From: " + sanitizeHeader(e.Cfg.From) + "\r\n" +
		"To: " + sanitizeHeader(strings.Join(to, ", ")) + "\r\n" +
		"Subject: " + sanitizeHeader(subject) + "\r\n"
}

// sanitizeHeader strips anything that could terminate a header line.
func sanitizeHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

func textPart(subtype string) map[string][]string {
	return map[string][]string{
		"Content-Type":              {"text/" + subtype + "; charset=utf-8"},
		"Content-Transfer-Encoding": {"quoted-printable"},
	}
}

func writeQuotedPrintable(dst interface{ Write([]byte) (int, error) }, body string) error {
	w := quotedprintable.NewWriter(dst)
	if _, err := w.Write([]byte(body)); err != nil {
		return fmt.Errorf("smtp: encode part: %w", err)
	}
	return w.Close()
}

// deliver runs one bounded SMTP exchange.
//
// Recipients are sanitized here, once, because net/smtp rejects a CR or LF at
// both RCPT and the header line: a clean header with a raw envelope would fail
// the send after the message was already built.
func (e *Email) deliver(msg string, to []string) error {
	clean := make([]string, 0, len(to))
	for _, addr := range to {
		if v := sanitizeHeader(addr); v != "" {
			clean = append(clean, v)
		}
	}
	if len(clean) == 0 {
		return fmt.Errorf("smtp: no recipients configured")
	}
	to = clean
	host := e.Cfg.SMTPHost
	serverName := host
	if i := strings.IndexByte(host, ':'); i > 0 {
		serverName = host[:i]
	}
	var auth smtp.Auth
	if e.Cfg.SMTPUser != "" {
		auth = smtp.PlainAuth(e.Cfg.SMTPUser, e.Cfg.SMTPUser, e.Cfg.SMTPPass, serverName)
	}

	tc := &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	if strings.HasSuffix(host, ":465") {
		return e.sendTLS(host, tc, msg, to, auth)
	}

	conn, err := net.DialTimeout("tcp", host, smtpTimeout)
	if err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		return fmt.Errorf("smtp deadline: %w", err)
	}
	cli, err := smtp.NewClient(conn, serverName)
	if err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	defer cli.Close()
	// STARTTLS stays opportunistic, exactly as smtp.SendMail behaved: a server that
	// offers it gets it, one that cannot is still delivered to.
	if ok, _ := cli.Extension("STARTTLS"); ok {
		if err := cli.StartTLS(tc); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	return e.mailVia(cli, msg, to, auth)
}

func (e *Email) sendTLS(host string, tc *tls.Config, msg string, to []string, auth smtp.Auth) error {
	dialer := &net.Dialer{Timeout: smtpTimeout}
	conn, err := tls.DialWithDialer(dialer, "tcp", host, tc)
	if err != nil {
		return fmt.Errorf("smtps: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		return fmt.Errorf("smtps deadline: %w", err)
	}
	cli, err := smtp.NewClient(conn, tc.ServerName)
	if err != nil {
		return err
	}
	defer cli.Close()
	return e.mailVia(cli, msg, to, auth)
}

func (e *Email) mailVia(cli *smtp.Client, msg string, to []string, auth smtp.Auth) error {
	if auth != nil {
		if ok, _ := cli.Extension("AUTH"); ok {
			if err := cli.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}
	// The envelope sender is sanitized too: net/smtp refuses a CR or LF here, and a
	// refused envelope would fail the whole send after the headers were already
	// built from a cleaned value.
	if err := cli.Mail(sanitizeHeader(e.Cfg.From)); err != nil {
		return err
	}
	for _, addr := range to {
		if err := cli.Rcpt(addr); err != nil {
			return err
		}
	}
	w, err := cli.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cli.Quit()
}
