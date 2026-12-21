package mime

import (
	"bytes"
	"errors"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"regexp"
	"strings"
	"time"
)

var (
	ErrMessageTooLarge = errors.New("email message exceeds maximum allowable size limit")
	ErrNestingTooDeep  = errors.New("nested multipart depth exceeds safe execution bounds")
)

type ParsedMessage struct {
	Subject     string
	Sender      string
	ReceivedAt  time.Time
	TextBody    string
	ICSContents [][]byte
}

type Parser struct {
	maxTotalBytes int64
	maxBodyBytes  int64
	maxDepth      int
}

func NewParser(maxTotalBytes, maxBodyBytes int64) *Parser {
	if maxTotalBytes <= 0 {
		maxTotalBytes = 10 * 1024 * 1024 // 10 MB default
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = 5 * 1024 * 1024 // 5 MB default
	}
	return &Parser{
		maxTotalBytes: maxTotalBytes,
		maxBodyBytes:  maxBodyBytes,
		maxDepth:      10,
	}
}

// Parse parses raw RFC 822 / MIME bytes safely with strict resource bounds.
func (p *Parser) Parse(rawMIME []byte) (*ParsedMessage, error) {
	if int64(len(rawMIME)) > p.maxTotalBytes {
		return nil, ErrMessageTooLarge
	}

	reader := bytes.NewReader(rawMIME)
	msg, err := mail.ReadMessage(reader)
	if err != nil {
		return nil, errors.New("invalid MIME message")
	}

	if len(msg.Header["From"]) > 1 || len(msg.Header["Content-Type"]) > 1 {
		return nil, errors.New("ambiguous message headers")
	}
	wordDecoder := &mime.WordDecoder{}
	subject, _ := wordDecoder.DecodeHeader(msg.Header.Get("Subject"))
	from, _ := wordDecoder.DecodeHeader(msg.Header.Get("From"))
	dateStr := msg.Header.Get("Date")
	receivedAt, err := mail.ParseDate(dateStr)
	if err != nil {
		receivedAt = time.Now()
	}

	contentType := msg.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain"
	}

	parsed := &ParsedMessage{
		Subject:    subject,
		Sender:     from,
		ReceivedAt: receivedAt,
	}

	var textParts []string
	var htmlParts []string

	err = p.parsePart(msg.Body, contentType, 0, &textParts, &htmlParts, &parsed.ICSContents)
	if err != nil {
		return nil, err
	}

	if len(textParts) > 0 {
		parsed.TextBody = strings.Join(textParts, "\n\n")
	} else if len(htmlParts) > 0 {
		combinedHTML := strings.Join(htmlParts, "\n\n")
		parsed.TextBody = StripHTML(combinedHTML)
	}

	// Bound final body size
	if int64(len(parsed.TextBody)) > p.maxBodyBytes {
		return nil, ErrMessageTooLarge
	}

	return parsed, nil
}

func hasClosingBoundary(data []byte, boundary string) bool {
	closeLine := []byte("--" + boundary + "--")
	for line := range bytes.Lines(data) {
		if bytes.Equal(bytes.TrimRight(line, " \t\r\n"), closeLine) {
			return true
		}
	}
	return false
}

func (p *Parser) parsePart(body io.Reader, contentTypeHeader string, depth int, textParts, htmlParts *[]string, icsParts *[][]byte) error {
	if depth > p.maxDepth {
		return ErrNestingTooDeep
	}

	mediaType, params, err := mime.ParseMediaType(contentTypeHeader)
	if err != nil {
		return errors.New("invalid MIME content type")
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("missing MIME boundary")
		}
		// NextPart can return EOF halfway through the final part headers.
		// Require the closing delimiter before accepting any earlier invitation.
		data, err := io.ReadAll(body)
		if err != nil || !hasClosingBoundary(data, boundary) {
			return errors.New("incomplete multipart message")
		}
		mr := multipart.NewReader(bytes.NewReader(data), boundary)
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return errors.New("invalid MIME boundary")
			}

			partCT := part.Header.Get("Content-Type")
			if partCT == "" {
				partCT = "text/plain"
			}

			// Check for ICS attachment filename
			disp := part.Header.Get("Content-Disposition")
			_, dispParams, _ := mime.ParseMediaType(disp)
			filename := strings.ToLower(dispParams["filename"])

			if strings.HasSuffix(filename, ".ics") {
				partCT = "text/calendar"
			}
			if err := p.parsePart(part, partCT, depth+1, textParts, htmlParts, icsParts); err != nil {
				return err
			}
		}
		return nil
	}

	if mediaType != "text/calendar" && mediaType != "text/plain" && mediaType != "text/html" {
		return nil
	}
	// Never extract an invitation from a truncated part.
	data, err := io.ReadAll(io.LimitReader(body, p.maxBodyBytes+1))
	if err != nil {
		return errors.New("incomplete MIME part")
	}
	if int64(len(data)) > p.maxBodyBytes {
		return ErrMessageTooLarge
	}
	if len(data) == 0 {
		return nil
	}
	switch mediaType {
	case "text/calendar":
		*icsParts = append(*icsParts, data)
	case "text/plain":
		*textParts = append(*textParts, string(data))
	case "text/html":
		*htmlParts = append(*htmlParts, string(data))
	}
	return nil
}

var (
	scriptRegex = regexp.MustCompile(`(?is)<(script|style|noscript|iframe|object|embed)[^>]*>.*?</(?:script|style|noscript|iframe|object|embed)>`)
	tagRegex    = regexp.MustCompile(`(?s)<[^>]+>`)
	spaceRegex  = regexp.MustCompile(`[ \t\r]+`)
	lineRegex   = regexp.MustCompile(`\n{3,}`)
)

// StripHTML converts HTML strings into sanitized, safe plain text.
func StripHTML(input string) string {
	// 1. Remove dangerous script/style tags and contents
	clean := scriptRegex.ReplaceAllString(input, " ")

	// 2. Convert block elements to newlines
	clean = strings.ReplaceAll(clean, "<br>", "\n")
	clean = strings.ReplaceAll(clean, "<br/>", "\n")
	clean = strings.ReplaceAll(clean, "<br />", "\n")
	clean = strings.ReplaceAll(clean, "</p>", "\n\n")
	clean = strings.ReplaceAll(clean, "</div>", "\n")
	clean = strings.ReplaceAll(clean, "</tr>", "\n")
	clean = strings.ReplaceAll(clean, "</li>", "\n")

	// 3. Strip remaining tags
	clean = tagRegex.ReplaceAllString(clean, "")

	// 4. Unescape HTML entities
	clean = html.UnescapeString(clean)

	// 5. Normalize whitespace
	clean = spaceRegex.ReplaceAllString(clean, " ")
	clean = lineRegex.ReplaceAllString(clean, "\n\n")

	return strings.TrimSpace(clean)
}
