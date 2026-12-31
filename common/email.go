package common

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

const smtpSessionTimeout = 30 * time.Second

// A delivery must use the same server, TLS policy and credentials throughout,
// even if the administrator edits the mail settings during the handshake.
type smtpSettings struct {
	server             string
	port               int
	from               string
	username           string
	password           string
	implicitTLS        bool
	startTLS           bool
	insecureSkipVerify bool
	forceLogin         bool
}

func smtpSettingsSnapshot() smtpSettings {
	OptionMapRWMutex.RLock()
	defer OptionMapRWMutex.RUnlock()
	return smtpSettings{
		server:             SMTPServer,
		port:               SMTPPort,
		from:               SMTPFrom,
		username:           SMTPAccount,
		password:           SMTPToken,
		implicitTLS:        SMTPSSLEnabled || (SMTPPort == 465 && !SMTPStartTLSEnabled),
		startTLS:           SMTPStartTLSEnabled,
		insecureSkipVerify: SMTPInsecureSkipVerify,
		forceLogin:         SMTPForceAuthLogin,
	}
}

func generateMessageID(from string) (string, error) {
	_, domain, ok := strings.Cut(from, "@")
	if !ok {
		return "", fmt.Errorf("invalid SMTP account")
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), GetRandomString(12), domain), nil
}

func (s smtpSettings) newClient(ctx context.Context, addr string) (*smtp.Client, func(), error) {
	deadline := time.Now().Add(smtpSessionTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	dialer := net.Dialer{Timeout: smtpSessionTimeout, Deadline: deadline}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	cleanup := func() {
		stopCancel()
		_ = rawConn.Close()
	}
	ready := false
	defer func() {
		if !ready {
			cleanup()
		}
	}()
	// The deadline covers the greeting, TLS handshake, authentication and DATA/QUIT,
	// rather than restarting the timeout for each SMTP command.
	if err := rawConn.SetDeadline(deadline); err != nil {
		return nil, nil, err
	}
	conn := rawConn
	config := &tls.Config{
		ServerName:         s.server,
		InsecureSkipVerify: s.insecureSkipVerify, // #nosec G402 -- admin-controlled SMTP compatibility option.
	}
	if s.implicitTLS {
		tlsConn := tls.Client(rawConn, config)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, nil, err
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, s.server)
	if err != nil {
		return nil, nil, err
	}
	if s.startTLS && !s.implicitTLS {
		if supported, _ := client.Extension("STARTTLS"); !supported {
			return nil, nil, fmt.Errorf("SMTP server does not support STARTTLS")
		}
		if err := client.StartTLS(config); err != nil {
			return nil, nil, err
		}
	}

	ready = true
	return client, cleanup, nil
}

func SendEmail(subject string, receiver string, content string) error {
	return SendEmailContext(context.Background(), subject, receiver, content)
}

// SendEmailContext sends an email within the caller's deadline or the default
// SMTP session limit, whichever comes first. Cancellation closes the connection.
func SendEmailContext(ctx context.Context, subject string, receiver string, content string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, smtpSessionTimeout)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	OptionMapRWMutex.RLock()
	provider := OptionMap["EmailProvider"]
	resendKey := OptionMap["ResendApiKey"]
	resendFrom := OptionMap["ResendFrom"]
	systemName := SystemName
	OptionMapRWMutex.RUnlock()
	// One selector controls delivery. Never fall back to a second provider:
	// a failed response does not prove that the first provider did not send.
	switch provider {
	case "resend":
		return sendResendEmail(ctx, resendKey, resendFrom, systemName, subject, receiver, content)
	case "", "smtp": // Preserve existing installations without a selector.
	default:
		return NewMessage("Email sending method must be SMTP or Resend")
	}
	settings := smtpSettingsSnapshot()
	if settings.from == "" { // for compatibility
		settings.from = settings.username
	}
	id, err := generateMessageID(settings.from)
	if err != nil {
		return err
	}
	if settings.server == "" && settings.username == "" {
		return NewMessage("SMTP server is not configured")
	}
	encodedSubject := fmt.Sprintf("=?UTF-8?B?%s?=", base64.StdEncoding.EncodeToString([]byte(subject)))
	mail := []byte(fmt.Sprintf("To: %s\r\n"+
		"From: %s <%s>\r\n"+
		"Subject: %s\r\n"+
		"Date: %s\r\n"+
		"Message-ID: %s\r\n"+ // 添加 Message-ID 头
		"Content-Type: text/html; charset=UTF-8\r\n\r\n%s\r\n",
		receiver, systemName, settings.from, encodedSubject, time.Now().Format(time.RFC1123Z), id, content))
	addr := net.JoinHostPort(settings.server, strconv.Itoa(settings.port))
	client, cleanup, err := settings.newClient(ctx, addr)
	if err != nil {
		return err
	}
	defer cleanup()
	if settings.username != "" && settings.password != "" {
		if err = client.Auth(&smtpAutoAuth{smtpSettings: settings}); err != nil {
			return err
		}
	}
	if err = client.Mail(settings.from); err != nil {
		return err
	}
	for receiver := range strings.SplitSeq(receiver, ";") {
		if err = client.Rcpt(receiver); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	_, err = w.Write(mail)
	if err != nil {
		return err
	}
	err = w.Close()
	if err != nil {
		return err
	}
	err = client.Quit()
	if err != nil {
		SysError(LogText("failed to send email to %s: %v", receiver, err))
	}
	return err
}
