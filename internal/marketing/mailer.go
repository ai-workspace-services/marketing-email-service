package marketing

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// TLSMode describes how TLS is negotiated with the SMTP server.
type TLSMode string

const (
	TLSModeNone     TLSMode = "none"
	TLSModeStartTLS TLSMode = "starttls"
	TLSModeImplicit TLSMode = "implicit"
	TLSModeAuto     TLSMode = "auto"
)

// ParseTLSMode normalises the provided value to a supported TLSMode.
func ParseTLSMode(value string) TLSMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto", "automatic", "detect":
		return TLSModeAuto
	case "none", "disable", "disabled", "off", "plain", "plaintext":
		return TLSModeNone
	case "implicit", "smtps":
		return TLSModeImplicit
	case "starttls", "start_tls", "start-tls":
		return TLSModeStartTLS
	default:
		return TLSModeAuto
	}
}

// SMTPConfig holds outbound SMTP connection settings.
type SMTPConfig struct {
	Host               string
	Port               int
	Username           string
	Password           string
	From               string
	ReplyTo            string
	Timeout            time.Duration
	TLSMode            TLSMode
	InsecureSkipVerify bool
}

// SMTPConfigFromEnv loads SMTP configuration from standard environment variables.
func SMTPConfigFromEnv() SMTPConfig {
	port := 587
	if rawPort := strings.TrimSpace(os.Getenv("SMTP_PORT")); rawPort != "" {
		if parsed, err := strconv.Atoi(rawPort); err == nil && parsed > 0 {
			port = parsed
		}
	}
	timeout := 10 * time.Second
	if rawTimeout := strings.TrimSpace(os.Getenv("SMTP_TIMEOUT")); rawTimeout != "" {
		if parsed, err := time.ParseDuration(rawTimeout); err == nil && parsed > 0 {
			timeout = parsed
		}
	}
	return SMTPConfig{
		Host:               strings.TrimSpace(os.Getenv("SMTP_HOST")),
		Port:               port,
		Username:           strings.TrimSpace(os.Getenv("SMTP_USERNAME")),
		Password:           os.Getenv("SMTP_PASSWORD"),
		From:               strings.TrimSpace(os.Getenv("SMTP_FROM")),
		ReplyTo:            strings.TrimSpace(os.Getenv("SMTP_REPLY_TO")),
		Timeout:            timeout,
		TLSMode:            ParseTLSMode(os.Getenv("SMTP_TLS_MODE")),
		InsecureSkipVerify: parseBool(os.Getenv("SMTP_INSECURE_SKIP_VERIFY")),
	}
}

func parseBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// MarketingRecipient marks promotional messages explicitly. Onboarding "hello"
// leaves this nil so only preference management is attached (no promotional footer/AD prefix).
type MarketingRecipient struct {
	UserID        string
	ExpectedEmail string
	Category      string
	Important     bool
	MonthlyDigest bool
}

// EmailMessage represents an outbound email payload.
type EmailMessage struct {
	To             []string
	Subject        string
	PlainBody      string
	HTMLBody       string
	Marketing      *MarketingRecipient
	ConsentVersion uint64
	MessageID      string
	UnsubscribeURL string
}

// Sender sends prepared email messages from the VPS/K3s Go service.
// Default implementations use SMTP (STARTTLS/implicit TLS); future VPS-side
// HTTP mail API proxy adapters (e.g., Resend or Gmail REST API) can implement
// this interface without exposing mail credentials to the Cloudflare Worker edge.
type Sender interface {
	Send(ctx context.Context, msg EmailMessage) error
}

// EmailSender aliases Sender for contract clarity across split service boundaries.
type EmailSender = Sender

// SenderFunc adapts a function to the Sender interface.
type SenderFunc func(ctx context.Context, msg EmailMessage) error

func (f SenderFunc) Send(ctx context.Context, msg EmailMessage) error {
	if f == nil {
		return nil
	}
	return f(ctx, msg)
}

// NoopSender logs and drops messages when SMTP is unconfigured.
var NoopSender Sender = SenderFunc(func(_ context.Context, msg EmailMessage) error {
	slog.Warn("smtp sender not configured; suppressing email delivery", "subject", msg.Subject)
	return nil
})

type smtpSender struct {
	host               string
	port               int
	username           string
	password           string
	from               *mail.Address
	replyTo            *mail.Address
	timeout            time.Duration
	tlsMode            TLSMode
	insecureSkipVerify bool
}

// NewSMTPSender constructs an SMTP Sender from cfg.
func NewSMTPSender(cfg SMTPConfig) (Sender, error) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return nil, errors.New("smtp host is required")
	}
	if cfg.Port <= 0 {
		cfg.Port = 587
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	from := strings.TrimSpace(cfg.From)
	if from == "" {
		return nil, errors.New("smtp from address is required")
	}
	fromAddr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, fmt.Errorf("invalid from address: %w", err)
	}
	var replyAddr *mail.Address
	if reply := strings.TrimSpace(cfg.ReplyTo); reply != "" {
		replyAddr, err = mail.ParseAddress(reply)
		if err != nil {
			return nil, fmt.Errorf("invalid reply-to address: %w", err)
		}
	}

	mode := ParseTLSMode(string(cfg.TLSMode))
	if mode == TLSModeAuto && cfg.Port == 465 {
		mode = TLSModeImplicit
	}

	return &smtpSender{
		host:               host,
		port:               cfg.Port,
		username:           strings.TrimSpace(cfg.Username),
		password:           cfg.Password,
		from:               fromAddr,
		replyTo:            replyAddr,
		timeout:            cfg.Timeout,
		tlsMode:            mode,
		insecureSkipVerify: cfg.InsecureSkipVerify,
	}, nil
}

func (s *smtpSender) Send(ctx context.Context, msg EmailMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.timeout)
			defer cancel()
		}
	}

	recipients, headerTo, err := s.parseRecipients(msg.To)
	if err != nil {
		return err
	}
	if len(recipients) == 0 {
		return errors.New("no recipients specified")
	}

	data, err := s.buildMessage(msg, headerTo)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))
	dialer := &net.Dialer{Timeout: s.timeout}
	if deadline, ok := ctx.Deadline(); ok {
		dialer.Deadline = deadline
	}

	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	conn := net.Conn(rawConn)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if s.tlsMode == TLSModeImplicit {
		tlsConn := tls.Client(rawConn, s.tlsConfig())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return err
		}
		conn = tlsConn
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		}
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return err
	}
	defer client.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			client.Close()
		case <-done:
		}
	}()
	defer close(done)

	switch s.tlsMode {
	case TLSModeStartTLS:
		if err := client.StartTLS(s.tlsConfig()); err != nil {
			return err
		}
	case TLSModeAuto:
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(s.tlsConfig()); err != nil {
				return err
			}
		}
	}

	if s.username != "" {
		auth := smtp.PlainAuth("", s.username, s.password, s.host)
		if err := client.Auth(auth); err != nil {
			return err
		}
	}

	if err := client.Mail(s.from.Address); err != nil {
		return err
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt.Address); err != nil {
			return err
		}
	}

	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(data); err != nil {
		writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}

func (s *smtpSender) parseRecipients(addresses []string) ([]*mail.Address, []string, error) {
	parsed := make([]*mail.Address, 0, len(addresses))
	headerValues := make([]string, 0, len(addresses))
	for _, addr := range addresses {
		value := strings.TrimSpace(addr)
		if value == "" {
			continue
		}
		parsedAddr, err := mail.ParseAddress(value)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid recipient address %q: %w", addr, err)
		}
		parsed = append(parsed, parsedAddr)
		headerValues = append(headerValues, parsedAddr.String())
	}
	return parsed, headerValues, nil
}

func (s *smtpSender) buildMessage(msg EmailMessage, headerTo []string) ([]byte, error) {
	if len(headerTo) == 0 {
		return nil, errors.New("no recipients specified")
	}
	var builder strings.Builder
	builder.Grow(512 + len(msg.PlainBody) + len(msg.HTMLBody))

	messageID := msg.MessageID
	if messageID == "" {
		var err error
		messageID, err = randomBoundary()
		if err != nil {
			return nil, err
		}
	}
	if len(messageID) > 100 || strings.IndexFunc(messageID, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-')
	}) >= 0 {
		return nil, errors.New("invalid message ID")
	}

	domain := "localhost"
	if index := strings.LastIndex(s.from.Address, "@"); index >= 0 {
		domain = s.from.Address[index+1:]
	}
	headers := []string{
		fmt.Sprintf("From: %s", s.from.String()),
		fmt.Sprintf("To: %s", strings.Join(headerTo, ", ")),
		fmt.Sprintf("Subject: %s", encodeHeader(msg.Subject)),
		"MIME-Version: 1.0",
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + messageID + "@" + domain + ">",
	}
	if s.replyTo != nil {
		headers = append(headers, fmt.Sprintf("Reply-To: %s", s.replyTo.String()))
	}
	if msg.UnsubscribeURL != "" {
		u, err := url.Parse(msg.UnsubscribeURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(msg.UnsubscribeURL, "\r\n<>") {
			return nil, errors.New("invalid unsubscribe URL")
		}
		headers = append(headers, "List-Unsubscribe: <"+msg.UnsubscribeURL+">", "List-Unsubscribe-Post: List-Unsubscribe=One-Click")
	}

	htmlBody := strings.TrimSpace(msg.HTMLBody)
	plainBody := strings.TrimSpace(msg.PlainBody)
	if htmlBody != "" {
		boundary, err := randomBoundary()
		if err != nil {
			return nil, err
		}
		headers = append(headers, fmt.Sprintf("Content-Type: multipart/alternative; boundary=\"%s\"", boundary))
		for _, h := range headers {
			builder.WriteString(h)
			builder.WriteString("\r\n")
		}
		builder.WriteString("\r\n")
		builder.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		plainEncoding, plainPayload := encodeTextPart(plainBody)
		builder.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		builder.WriteString("Content-Transfer-Encoding: " + plainEncoding + "\r\n\r\n")
		builder.WriteString(plainPayload)
		builder.WriteString("\r\n\r\n")
		builder.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		builder.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
		builder.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		builder.WriteString(toQuotedPrintable(htmlBody))
		builder.WriteString("\r\n\r\n")
		builder.WriteString(fmt.Sprintf("--%s--\r\n", boundary))
	} else {
		plainEncoding, plainPayload := encodeTextPart(plainBody)
		headers = append(headers, "Content-Type: text/plain; charset=UTF-8")
		headers = append(headers, "Content-Transfer-Encoding: "+plainEncoding)
		for _, h := range headers {
			builder.WriteString(h)
			builder.WriteString("\r\n")
		}
		builder.WriteString("\r\n")
		builder.WriteString(plainPayload)
		builder.WriteString("\r\n")
	}
	return []byte(builder.String()), nil
}

func (s *smtpSender) tlsConfig() *tls.Config {
	return &tls.Config{
		ServerName:         s.host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: s.insecureSkipVerify,
	}
}

func encodeTextPart(body string) (encoding, payload string) {
	normalized := normalizeNewlines(body)
	if isASCII(normalized) {
		return "7bit", normalized
	}
	return "quoted-printable", toQuotedPrintable(normalized)
}

func encodeHeader(value string) string {
	if value == "" || isASCII(value) {
		return value
	}
	return mime.QEncoding.Encode("utf-8", value)
}

func isASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] >= 128 {
			return false
		}
	}
	return true
}

func normalizeNewlines(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	return strings.ReplaceAll(value, "\n", "\r\n")
}

func randomBoundary() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func toQuotedPrintable(value string) string {
	normalized := normalizeNewlines(value)
	var buf bytes.Buffer
	writer := quotedprintable.NewWriter(&buf)
	if _, err := writer.Write([]byte(normalized)); err != nil {
		return normalized
	}
	if err := writer.Close(); err != nil {
		return normalized
	}
	return buf.String()
}
