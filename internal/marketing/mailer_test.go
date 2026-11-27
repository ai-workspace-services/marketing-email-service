package marketing

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseTLSMode(t *testing.T) {
	cases := map[string]TLSMode{
		"":          TLSModeAuto,
		"auto":      TLSModeAuto,
		"automatic": TLSModeAuto,
		"detect":    TLSModeAuto,
		"starttls":  TLSModeStartTLS,
		"start_tls": TLSModeStartTLS,
		"start-tls": TLSModeStartTLS,
		"implicit":  TLSModeImplicit,
		"smtps":     TLSModeImplicit,
		"none":      TLSModeNone,
		"disable":   TLSModeNone,
		"disabled":  TLSModeNone,
		"off":       TLSModeNone,
		"plain":     TLSModeNone,
		"plaintext": TLSModeNone,
		"unknown":   TLSModeAuto,
	}
	for input, expected := range cases {
		if mode := ParseTLSMode(input); mode != expected {
			t.Errorf("ParseTLSMode(%q) = %q, want %q", input, mode, expected)
		}
	}
}

func TestNewImplicitModeAutodetect(t *testing.T) {
	sender, err := NewSMTPSender(SMTPConfig{
		Host: "smtp.example.com",
		Port: 465,
		From: "Example <no-reply@example.com>",
	})
	if err != nil {
		t.Fatalf("NewSMTPSender: %v", err)
	}
	s, ok := sender.(*smtpSender)
	if !ok {
		t.Fatalf("expected *smtpSender, got %T", sender)
	}
	if s.tlsMode != TLSModeImplicit {
		t.Fatalf("expected tlsMode %q, got %q", TLSModeImplicit, s.tlsMode)
	}
}

func TestBuildMessageEncodesNonASCIIPlainPart(t *testing.T) {
	sender, err := NewSMTPSender(SMTPConfig{Host: "smtp.example.com", From: "a@example.com"})
	if err != nil {
		t.Fatalf("NewSMTPSender: %v", err)
	}
	s := sender.(*smtpSender)

	ascii, err := s.buildMessage(EmailMessage{PlainBody: "code 418062"}, []string{"b@example.com"})
	if err != nil {
		t.Fatalf("buildMessage ASCII: %v", err)
	}
	if !strings.Contains(string(ascii), "Content-Transfer-Encoding: 7bit") {
		t.Fatal("all-ASCII plain part should be sent as 7bit")
	}

	chinese, err := s.buildMessage(EmailMessage{PlainBody: "验证码 418062"}, []string{"b@example.com"})
	if err != nil {
		t.Fatalf("buildMessage UTF-8: %v", err)
	}
	body := string(chinese)
	if strings.Contains(body, "Content-Transfer-Encoding: 7bit") {
		t.Fatalf("non-ASCII plain part declared 7bit:\n%s", body)
	}
	if !strings.Contains(body, "Content-Transfer-Encoding: quoted-printable") {
		t.Fatalf("non-ASCII plain part was not quoted-printable:\n%s", body)
	}
}

func TestOneClickUnsubscribeHeadersAndMessageID(t *testing.T) {
	sender, err := NewSMTPSender(SMTPConfig{Host: "smtp.example.com", From: "mail@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	s := sender.(*smtpSender)
	raw, err := s.buildMessage(EmailMessage{
		MessageID:      "delivery-123",
		PlainBody:      "Update",
		HTMLBody:       "<p>Update</p>",
		UnsubscribeURL: "https://console.example/api/auth/email-unsubscribe?key=opaque",
	}, []string{"user@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "List-Unsubscribe: <https://console.example/") ||
		!strings.Contains(text, "List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n") ||
		!strings.Contains(text, "Message-ID: <delivery-123@example.com>\r\n") ||
		!strings.Contains(text, "multipart/alternative") {
		t.Fatalf("expected MIME/unsubscribe/Message-ID headers missing:\n%s", text)
	}
	for _, badURL := range []string{"javascript:alert(1)", "https://example.com/\r\nX-Injected: yes", "http://example.com/unsubscribe"} {
		if _, err = s.buildMessage(EmailMessage{UnsubscribeURL: badURL}, []string{"user@example.com"}); err == nil {
			t.Fatalf("unsafe unsubscribe URL %q accepted", badURL)
		}
	}
	if _, err = s.buildMessage(EmailMessage{MessageID: "bad\r\nX-Injected: yes"}, []string{"user@example.com"}); err == nil {
		t.Fatal("unsafe message ID accepted")
	}
}

func TestSMTPSenderLiveMockServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	received := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(conn)
		writeLine := func(line string) {
			_, _ = fmt.Fprintf(conn, "%s\r\n", line)
		}
		writeLine("220 mock-smtp ESMTP ready")
		var payload strings.Builder
		inData := false
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					inData = false
					writeLine("250 2.0.0 Ok: queued")
					continue
				}
				payload.WriteString(line)
				continue
			}
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				writeLine("250-mock-smtp")
				writeLine("250 AUTH PLAIN")
			case strings.HasPrefix(upper, "AUTH "):
				writeLine("235 2.7.0 Authentication successful")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				writeLine("250 2.1.0 Ok")
			case strings.HasPrefix(upper, "RCPT TO:"):
				writeLine("250 2.1.5 Ok")
			case upper == "DATA":
				inData = true
				writeLine("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				writeLine("221 2.0.0 Bye")
				received <- payload.String()
				return
			default:
				writeLine("250 Ok")
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	sender, err := NewSMTPSender(SMTPConfig{
		Host:     host,
		Port:     port,
		From:     "Marketing <marketing@example.com>",
		TLSMode:  TLSModeNone,
		Timeout:  3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = sender.Send(context.Background(), EmailMessage{
		MessageID:      "msg-1",
		To:             []string{"user@example.com"},
		Subject:        "AD: Product Launch",
		PlainBody:      "Hello world",
		HTMLBody:       "<p>Hello world</p>",
		UnsubscribeURL: "https://console.example/api/auth/email-unsubscribe?key=opaque",
	})
	if err != nil {
		t.Fatalf("SMTP Send failed: %v", err)
	}
	raw := <-received
	if !strings.Contains(raw, "Subject: AD: Product Launch") || !strings.Contains(raw, "List-Unsubscribe-Post: List-Unsubscribe=One-Click") {
		t.Fatalf("unexpected raw SMTP payload:\n%s", raw)
	}
}
