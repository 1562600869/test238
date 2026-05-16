package main

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	From      string
	To        []string
	CC        []string
	Subject   string
	Body      string
	Attach    []string
	SMTPHost  string
	SMTPPort  string
	User      string
	Pass      string
	Verbose   bool
}

type SMTPClient struct {
	conn     net.Conn
	reader   *bufio.Reader
	writer   *bufio.Writer
	host     string
	verbose  bool
	hasTLS   bool
}

func main() {
	config := parseFlags()
	
	if err := sendEmail(config); err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}
	
	fmt.Println("Email sent successfully!")
}

func parseFlags() *Config {
	config := &Config{}
	
	flag.StringVar(&config.From, "from", "", "Sender email address")
	to := flag.String("to", "", "Recipient email addresses (comma-separated)")
	cc := flag.String("cc", "", "CC email addresses (comma-separated)")
	flag.StringVar(&config.Subject, "subject", "", "Email subject")
	flag.StringVar(&config.Body, "body", "", "Email body")
	attach := flag.String("attach", "", "Attachment file paths (comma-separated)")
	flag.StringVar(&config.SMTPHost, "smtp-host", "", "SMTP server host")
	flag.StringVar(&config.SMTPPort, "smtp-port", "587", "SMTP server port")
	flag.StringVar(&config.User, "user", "", "SMTP username")
	flag.StringVar(&config.Pass, "pass", "", "SMTP password")
	flag.BoolVar(&config.Verbose, "verbose", false, "Enable verbose logging")
	
	flag.Parse()
	
	if *to != "" {
		config.To = strings.Split(*to, ",")
	}
	if *cc != "" {
		config.CC = strings.Split(*cc, ",")
	}
	if *attach != "" {
		config.Attach = strings.Split(*attach, ",")
	}
	
	if config.From == "" || len(config.To) == 0 || config.SMTPHost == "" {
		flag.Usage()
		os.Exit(1)
	}
	
	if config.User == "" {
		config.User = config.From
	}
	
	return config
}

func (c *SMTPClient) logf(format string, args ...interface{}) {
	if c.verbose {
		fmt.Printf("[SMTP] %s\n", fmt.Sprintf(format, args...))
	}
}

func (c *SMTPClient) readResponse() (int, string, error) {
	line, err := c.reader.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimRight(line, "\r\n")
	c.logf("S: %s", line)
	
	var code int
	var message string
	_, err = fmt.Sscanf(line, "%d %s", &code, &message)
	if err != nil {
		return 0, line, nil
	}
	
	for strings.HasSuffix(line, "-") {
		line, err = c.reader.ReadString('\n')
		if err != nil {
			return code, message, err
		}
		line = strings.TrimRight(line, "\r\n")
		c.logf("S: %s", line)
	}
	
	return code, message, nil
}

func (c *SMTPClient) sendCommand(format string, args ...interface{}) error {
	cmd := fmt.Sprintf(format, args...)
	c.logf("C: %s", cmd)
	_, err := c.writer.WriteString(cmd + "\r\n")
	if err != nil {
		return err
	}
	return c.writer.Flush()
}

func (c *SMTPClient) sendCommandWithResponse(format string, args ...interface{}) (int, string, error) {
	if err := c.sendCommand(format, args...); err != nil {
		return 0, "", err
	}
	return c.readResponse()
}

func sendEmail(config *Config) error {
	client := &SMTPClient{
		host:    config.SMTPHost,
		verbose: config.Verbose,
	}
	
	addr := fmt.Sprintf("%s:%s", config.SMTPHost, config.SMTPPort)
	client.logf("Connecting to %s...", addr)
	
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return fmt.Errorf("failed to connect: %v", err)
	}
	client.conn = conn
	client.reader = bufio.NewReader(conn)
	client.writer = bufio.NewWriter(conn)
	
	code, _, err := client.readResponse()
	if err != nil {
		return fmt.Errorf("failed to read greeting: %v", err)
	}
	if code != 220 {
		return fmt.Errorf("invalid greeting code: %d", code)
	}
	
	ehloResp, err := client.ehlo()
	if err != nil {
		return err
	}
	
	if strings.Contains(ehloResp, "STARTTLS") {
		client.logf("Server supports STARTTLS, upgrading connection...")
		if err := client.startTLS(); err != nil {
			return err
		}
		ehloResp, err = client.ehloAfterTLS()
		if err != nil {
			return err
		}
	}
	
	if strings.Contains(ehloResp, "AUTH") {
		if strings.Contains(ehloResp, "LOGIN") {
			client.logf("Using AUTH LOGIN...")
			if err := client.authLogin(config.User, config.Pass); err != nil {
				return err
			}
		} else if strings.Contains(ehloResp, "PLAIN") {
			client.logf("Using AUTH PLAIN...")
			if err := client.authPlain(config.User, config.Pass); err != nil {
				return err
			}
		}
	}
	
	if err := client.mailFrom(config.From); err != nil {
		return err
	}
	
	allRecipients := append(config.To, config.CC...)
	for _, rcpt := range allRecipients {
		rcpt = strings.TrimSpace(rcpt)
		if rcpt == "" {
			continue
		}
		if err := client.rcptTo(rcpt); err != nil {
			return err
		}
	}
	
	if err := client.data(); err != nil {
		return err
	}
	
	emailData, err := buildEmail(config)
	if err != nil {
		return err
	}
	
	client.logf("Sending email data (%d bytes)...", len(emailData))
	_, err = client.conn.Write([]byte(emailData))
	if err != nil {
		return err
	}
	
	code, _, err = client.readResponse()
	if err != nil {
		return fmt.Errorf("failed to read data response: %v", err)
	}
	if code != 250 {
		return fmt.Errorf("data command failed with code: %d", code)
	}
	
	return client.quit()
}

func (c *SMTPClient) ehlo() (string, error) {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "localhost"
	}
	
	code, msg, err := c.sendCommandWithResponse("EHLO %s", hostname)
	if err != nil {
		return "", fmt.Errorf("EHLO failed: %v", err)
	}
	if code != 250 {
		return "", fmt.Errorf("EHLO failed with code: %d", code)
	}
	
	c.logf("EHLO successful, capabilities: %s", msg)
	return msg, nil
}

func (c *SMTPClient) startTLS() error {
	code, _, err := c.sendCommandWithResponse("STARTTLS")
	if err != nil {
		return fmt.Errorf("STARTTLS failed: %v", err)
	}
	if code != 220 {
		return fmt.Errorf("STARTTLS failed with code: %d", code)
	}
	
	tlsConfig := &tls.Config{
		ServerName:         c.host,
		InsecureSkipVerify: true,
	}
	
	tlsConn := tls.Client(c.conn, tlsConfig)
	if err := tlsConn.Handshake(); err != nil {
		return fmt.Errorf("TLS handshake failed: %v", err)
	}
	
	c.logf("TLS handshake successful")
	c.conn = tlsConn
	c.reader = bufio.NewReader(tlsConn)
	c.writer = bufio.NewWriter(tlsConn)
	c.hasTLS = true
	
	return nil
}

func (c *SMTPClient) ehloAfterTLS() (string, error) {
	c.logf("C: EHLO localhost")
	_, err := c.conn.Write([]byte("EHLO localhost\r\n"))
	if err != nil {
		return "", fmt.Errorf("EHLO after TLS failed: %v", err)
	}
	
	var fullMsg strings.Builder
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		c.logf("S: %s", line)
		
		fullMsg.WriteString(line)
		fullMsg.WriteString(" ")
		
		if !strings.HasPrefix(line[4:], "-") {
			break
		}
	}
	
	return fullMsg.String(), nil
}

func (c *SMTPClient) authLogin(user, pass string) error {
	code, _, err := c.sendCommandWithResponse("AUTH LOGIN")
	if err != nil {
		return fmt.Errorf("AUTH LOGIN failed: %v", err)
	}
	if code != 334 {
		return fmt.Errorf("AUTH LOGIN failed with code: %d", code)
	}
	
	userB64 := base64.StdEncoding.EncodeToString([]byte(user))
	code, _, err = c.sendCommandWithResponse(userB64)
	if err != nil {
		return fmt.Errorf("username failed: %v", err)
	}
	if code != 334 {
		return fmt.Errorf("username failed with code: %d", code)
	}
	
	passB64 := base64.StdEncoding.EncodeToString([]byte(pass))
	code, _, err = c.sendCommandWithResponse(passB64)
	if err != nil {
		return fmt.Errorf("password failed: %v", err)
	}
	if code != 235 {
		return fmt.Errorf("authentication failed with code: %d", code)
	}
	
	c.logf("Authentication successful")
	return nil
}

func (c *SMTPClient) authPlain(user, pass string) error {
	authStr := "\x00" + user + "\x00" + pass
	authB64 := base64.StdEncoding.EncodeToString([]byte(authStr))
	
	code, _, err := c.sendCommandWithResponse("AUTH PLAIN %s", authB64)
	if err != nil {
		return fmt.Errorf("AUTH PLAIN failed: %v", err)
	}
	if code != 235 {
		return fmt.Errorf("authentication failed with code: %d", code)
	}
	
	c.logf("Authentication successful")
	return nil
}

func (c *SMTPClient) mailFrom(from string) error {
	code, _, err := c.sendCommandWithResponse("MAIL FROM:<%s>", from)
	if err != nil {
		return fmt.Errorf("MAIL FROM failed: %v", err)
	}
	if code != 250 {
		return fmt.Errorf("MAIL FROM failed with code: %d", code)
	}
	c.logf("MAIL FROM successful: %s", from)
	return nil
}

func (c *SMTPClient) rcptTo(to string) error {
	code, _, err := c.sendCommandWithResponse("RCPT TO:<%s>", to)
	if err != nil {
		return fmt.Errorf("RCPT TO failed: %v", err)
	}
	if code != 250 {
		return fmt.Errorf("RCPT TO failed with code: %d", code)
	}
	c.logf("RCPT TO successful: %s", to)
	return nil
}

func (c *SMTPClient) data() error {
	code, _, err := c.sendCommandWithResponse("DATA")
	if err != nil {
		return fmt.Errorf("DATA failed: %v", err)
	}
	if code != 354 {
		return fmt.Errorf("DATA failed with code: %d", code)
	}
	c.logf("DATA command accepted, ready to send content")
	return nil
}

func (c *SMTPClient) quit() error {
	code, _, err := c.sendCommandWithResponse("QUIT")
	if err != nil {
		return fmt.Errorf("QUIT failed: %v", err)
	}
	if code != 221 {
		return fmt.Errorf("QUIT failed with code: %d", code)
	}
	c.logf("QUIT successful")
	return c.conn.Close()
}

func dotStuffing(text string) string {
	lines := strings.Split(text, "\n")
	var result []string
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, ".") {
			line = "." + line
		}
		result = append(result, line)
	}
	return strings.Join(result, "\r\n")
}

func buildEmail(config *Config) (string, error) {
	var sb strings.Builder
	
	boundary := "----=_Part_" + fmt.Sprintf("%d", time.Now().UnixNano())
	
	sb.WriteString(fmt.Sprintf("From: %s\r\n", config.From))
	sb.WriteString(fmt.Sprintf("To: %s\r\n", strings.Join(config.To, ", ")))
	if len(config.CC) > 0 {
		sb.WriteString(fmt.Sprintf("Cc: %s\r\n", strings.Join(config.CC, ", ")))
	}
	if config.Subject != "" {
		encodedSubject := encodeSubject(config.Subject)
		sb.WriteString(fmt.Sprintf("Subject: %s\r\n", encodedSubject))
	}
	
	date := time.Now().Format(time.RFC1123Z)
	sb.WriteString(fmt.Sprintf("Date: %s\r\n", date))
	
	stuffedBody := dotStuffing(config.Body)
	
	if len(config.Attach) > 0 {
		sb.WriteString("MIME-Version: 1.0\r\n")
		sb.WriteString(fmt.Sprintf("Content-Type: multipart/mixed; boundary=\"%s\"\r\n", boundary))
		sb.WriteString("\r\n")
		
		sb.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		sb.WriteString("Content-Type: text/plain; charset=\"UTF-8\"\r\n")
		sb.WriteString("Content-Transfer-Encoding: 8bit\r\n")
		sb.WriteString("\r\n")
		sb.WriteString(stuffedBody)
		sb.WriteString("\r\n")
		
		for _, attachPath := range config.Attach {
			attachPath = strings.TrimSpace(attachPath)
			if attachPath == "" {
				continue
			}
			
			attachment, err := buildAttachment(attachPath, boundary)
			if err != nil {
				return "", err
			}
			sb.WriteString(attachment)
		}
		
		sb.WriteString(fmt.Sprintf("--%s--\r\n", boundary))
	} else {
		sb.WriteString("MIME-Version: 1.0\r\n")
		sb.WriteString("Content-Type: text/plain; charset=\"UTF-8\"\r\n")
		sb.WriteString("Content-Transfer-Encoding: 8bit\r\n")
		sb.WriteString("\r\n")
		sb.WriteString(stuffedBody)
	}
	
	sb.WriteString("\r\n.\r\n")
	
	return sb.String(), nil
}

func encodeSubject(subject string) string {
	if !needsEncoding(subject) {
		return subject
	}
	
	subjectBytes := []byte(subject)
	encoded := base64.StdEncoding.EncodeToString(subjectBytes)
	
	var chunks []string
	for i := 0; i < len(encoded); i += 75 {
		end := i + 75
		if end > len(encoded) {
			end = len(encoded)
		}
		chunks = append(chunks, encoded[i:end])
	}
	
	if len(chunks) == 1 {
		return fmt.Sprintf("=?UTF-8?B?%s?=", chunks[0])
	}
	
	var result []string
	for _, chunk := range chunks {
		result = append(result, fmt.Sprintf("=?UTF-8?B?%s?=", chunk))
	}
	
	return strings.Join(result, "\r\n\t")
}

func needsEncoding(s string) bool {
	for _, r := range s {
		if r > 127 {
			return true
		}
	}
	return false
}

func buildAttachment(filePath, boundary string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to open attachment: %v", err)
	}
	defer file.Close()
	
	fileName := filepath.Base(filePath)
	encodedName := mime.QEncoding.Encode("UTF-8", fileName)
	
	content, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf("failed to read attachment: %v", err)
	}
	
	encodedContent := base64.StdEncoding.EncodeToString(content)
	
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("--%s\r\n", boundary))
	sb.WriteString(fmt.Sprintf("Content-Type: application/octet-stream; name=\"%s\"\r\n", encodedName))
	sb.WriteString("Content-Transfer-Encoding: base64\r\n")
	sb.WriteString(fmt.Sprintf("Content-Disposition: attachment; filename=\"%s\"\r\n", encodedName))
	sb.WriteString("\r\n")
	
	for i := 0; i < len(encodedContent); i += 76 {
		end := i + 76
		if end > len(encodedContent) {
			end = len(encodedContent)
		}
		sb.WriteString(encodedContent[i:end])
		sb.WriteString("\r\n")
	}
	
	return sb.String(), nil
}
