package alerts

import (
	"crypto/tls"
	"fmt"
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

// smtpTimeout bounds one whole SMTP exchange.
const smtpTimeout = 10 * time.Second

func (e *Email) Send(title, body string) error {
	host := e.Cfg.SMTPHost
	serverName := host
	if i := strings.IndexByte(host, ':'); i > 0 {
		serverName = host[:i]
	}
	msg := "From: " + e.Cfg.From + "\r\n" +
		"To: " + strings.Join(e.Cfg.To, ", ") + "\r\n" +
		"Subject: " + title + "\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"

	var auth smtp.Auth
	if e.Cfg.SMTPUser != "" {
		auth = smtp.PlainAuth(e.Cfg.SMTPUser, e.Cfg.SMTPUser, e.Cfg.SMTPPass, serverName)
	}

	tc := &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	if strings.HasSuffix(host, ":465") {
		return e.sendTLS(host, tc, msg, auth)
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
	// Quit is explicit, exactly as smtp.SendMail does it: Close alone does not
	// guarantee the server sees the end of the session before the socket closes.
	defer cli.Close()
	// STARTTLS stays opportunistic, exactly as smtp.SendMail behaved: a server that
	// offers it gets it, one that cannot is still delivered to.
	if ok, _ := cli.Extension("STARTTLS"); ok {
		if err := cli.StartTLS(tc); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	return e.mailVia(cli, msg, auth)
}

func (e *Email) sendTLS(host string, tc *tls.Config, msg string, auth smtp.Auth) error {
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
	return e.mailVia(cli, msg, auth)
}

func (e *Email) mailVia(cli *smtp.Client, msg string, auth smtp.Auth) error {
	if auth != nil {
		if ok, _ := cli.Extension("AUTH"); ok {
			if err := cli.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}
	if err := cli.Mail(e.Cfg.From); err != nil {
		return err
	}
	for _, to := range e.Cfg.To {
		if err := cli.Rcpt(to); err != nil {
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
