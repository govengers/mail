package smtp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"sort"
	"strings"
	"time"

	netmail "net/mail"

	"github.com/govengers/mail"
)

// maximumLineLength is where a header line is folded (RFC 5322 recommends 78 characters).
const maximumLineLength = 78

// compose writes message as an RFC 5322 message with CRLF line endings: multipart/alternative
// for text and HTML, inside multipart/related with the inline attachments, inside multipart/mixed
// with the regular attachments.
func compose(message *mail.Message, now time.Time) ([]byte, error) {
	from, err := netmail.ParseAddress(message.From)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	writeHeader(&buffer, "From", from.String())
	recipients, err := formatAddresses(message.To)
	if err != nil {
		return nil, err
	}
	writeHeader(&buffer, "To", recipients)
	if message.ReplyTo != "" {
		replyTo, err := formatAddresses([]string{message.ReplyTo})
		if err != nil {
			return nil, err
		}
		writeHeader(&buffer, "Reply-To", replyTo)
	}
	writeHeader(&buffer, "Subject", mime.QEncoding.Encode("utf-8", message.Subject))
	writeHeader(&buffer, "Date", now.Format(time.RFC1123Z))
	writeHeader(&buffer, "Message-ID", messageID(from.Address, message.IdempotencyKey))
	writeHeader(&buffer, "MIME-Version", "1.0")
	for _, name := range sortedNames(message.Headers) {
		writeHeader(&buffer, textproto.CanonicalMIMEHeaderKey(name), mime.QEncoding.Encode("utf-8", message.Headers[name]))
	}
	if err := writeBody(&buffer, message); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func formatAddresses(addresses []string) (string, error) {
	formatted := make([]string, 0, len(addresses))
	for _, address := range addresses {
		parsed, err := netmail.ParseAddress(address)
		if err != nil {
			return "", err
		}
		formatted = append(formatted, parsed.String())
	}
	return strings.Join(formatted, ", "), nil
}

// messageID returns a Message-ID in the sender's domain: derived from the idempotency key, so
// every retry of one job carries the same ID and receivers that deduplicate on it drop the second
// copy, or random without a key.
func messageID(from, idempotencyKey string) string {
	var local string
	if idempotencyKey != "" {
		sum := sha256.Sum256([]byte(idempotencyKey))
		local = hex.EncodeToString(sum[:])
	} else {
		random := make([]byte, 16)
		_, _ = rand.Read(random) // crypto/rand.Read never fails (Go 1.24)
		local = hex.EncodeToString(random)
	}
	return "<" + local + "@" + from[strings.LastIndexByte(from, '@')+1:] + ">"
}

// writeHeader writes one header field, folded at spaces so no line exceeds maximumLineLength
// where the value allows it. Values never hold line breaks (Message.Validate).
func writeHeader(buffer *bytes.Buffer, name, value string) {
	line := name + ":"
	for _, word := range strings.Split(value, " ") {
		if len(line)+1+len(word) > maximumLineLength && strings.TrimSpace(line) != name+":" {
			buffer.WriteString(line + "\r\n")
			line = ""
		}
		line += " " + word
	}
	buffer.WriteString(line + "\r\n")
}

// entity is a MIME entity: its header fields and its encoded body.
type entity struct {
	header textproto.MIMEHeader
	body   []byte
}

// writeBody writes the alternatives, inside multipart/related with the inline attachments, inside
// multipart/mixed with the regular attachments; a level without attachments is left out.
func writeBody(buffer *bytes.Buffer, message *mail.Message) error {
	content, err := alternativesEntity(message)
	if err != nil {
		return err
	}
	var inline, regular []*mail.Attachment
	for index := range message.Attachments {
		if attachment := &message.Attachments[index]; attachment.ContentID != "" {
			inline = append(inline, attachment)
		} else {
			regular = append(regular, attachment)
		}
	}
	if len(inline) > 0 {
		rootType, _, _ := strings.Cut(content.header.Get("Content-Type"), ";") // RFC 2387's type parameter
		if content, err = multipartEntity("multipart/related", map[string]string{"type": rootType}, content, inline); err != nil {
			return err
		}
	}
	if len(regular) > 0 {
		if content, err = multipartEntity("multipart/mixed", nil, content, regular); err != nil {
			return err
		}
	}
	writeEntity(buffer, content)
	return nil
}

// multipartEntity is a multipart entity of mediaType: first, then the attachments.
func multipartEntity(mediaType string, parameters map[string]string, first *entity, attachments []*mail.Attachment) (*entity, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(first.header)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(first.body); err != nil {
		return nil, err
	}
	for _, attachment := range attachments {
		if err := writeAttachment(writer, attachment); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	header := map[string]string{"boundary": writer.Boundary()}
	for name, value := range parameters {
		header[name] = value
	}
	return &entity{header: textproto.MIMEHeader{"Content-Type": {mime.FormatMediaType(mediaType, header)}}, body: body.Bytes()}, nil
}

// writeEntity writes the entity as the rest of the message: its header fields, a blank line, its body.
func writeEntity(buffer *bytes.Buffer, part *entity) {
	for _, name := range []string{"Content-Type", "Content-Transfer-Encoding"} {
		if value := part.header.Get(name); value != "" {
			writeHeader(buffer, name, value)
		}
	}
	buffer.WriteString("\r\n")
	buffer.Write(part.body)
}

// alternativesEntity is the text part, the HTML part, or both as multipart/alternative.
func alternativesEntity(message *mail.Message) (*entity, error) {
	switch {
	case message.HTML == "":
		return textEntity("text/plain", message.Text)
	case message.Text == "":
		return textEntity("text/html", message.HTML)
	}
	var body bytes.Buffer
	alternative := multipart.NewWriter(&body)
	for _, content := range []struct{ mediaType, text string }{{"text/plain", message.Text}, {"text/html", message.HTML}} {
		part, err := textEntity(content.mediaType, content.text)
		if err != nil {
			return nil, err
		}
		writer, err := alternative.CreatePart(part.header)
		if err != nil {
			return nil, err
		}
		if _, err := writer.Write(part.body); err != nil {
			return nil, err
		}
	}
	if err := alternative.Close(); err != nil {
		return nil, err
	}
	header := textproto.MIMEHeader{"Content-Type": {mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": alternative.Boundary()})}}
	return &entity{header: header, body: body.Bytes()}, nil
}

func textEntity(mediaType, text string) (*entity, error) {
	var body bytes.Buffer
	if err := writeQuotedPrintable(&body, text); err != nil {
		return nil, err
	}
	return &entity{
		header: textproto.MIMEHeader{
			"Content-Type":              {mediaType + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		},
		body: body.Bytes(),
	}, nil
}

func writeQuotedPrintable(writer io.Writer, content string) error {
	encoder := quotedprintable.NewWriter(writer)
	if _, err := encoder.Write([]byte(content)); err != nil {
		return err
	}
	return encoder.Close()
}

// writeAttachment writes the attachment as a base64 part: inline with its Content-ID, or as a file.
func writeAttachment(writer *multipart.Writer, attachment *mail.Attachment) error {
	contentType := attachment.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	header := textproto.MIMEHeader{
		"Content-Type":              {contentType},
		"Content-Transfer-Encoding": {"base64"},
		"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": attachment.Filename})},
	}
	if attachment.ContentID != "" { // the characters need no quoting (Attachment.validate)
		header.Set("Content-ID", "<"+attachment.ContentID+">")
		header.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": attachment.Filename}))
	}
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(attachment.Content)
	for len(encoded) > 76 {
		if _, err := io.WriteString(part, encoded[:76]+"\r\n"); err != nil {
			return err
		}
		encoded = encoded[76:]
	}
	_, err = io.WriteString(part, encoded+"\r\n")
	return err
}

func sortedNames(headers map[string]string) []string {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
