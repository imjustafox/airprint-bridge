package ipp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/rs/zerolog"
)

// IPP operation codes
const (
	OpPrintJob            = 0x0002
	OpValidateJob         = 0x0004
	OpGetJobAttributes    = 0x0009
	OpGetJobs             = 0x000a
	OpGetPrinterAttributes = 0x000b
	OpCancelJob           = 0x0008
)

// IPP status codes
const (
	StatusOK                    = 0x0000
	StatusOKIgnoredOrSubstituted = 0x0001
	StatusClientErrorBadRequest = 0x0400
	StatusClientErrorNotFound   = 0x0406
	StatusServerErrorInternalError = 0x0500
)

// IPP attribute tags
const (
	TagEnd              = 0x03
	TagOperationAttrs   = 0x01
	TagJobAttrs         = 0x02
	TagPrinterAttrs     = 0x04
	TagUnsupportedAttrs = 0x05
	TagInteger          = 0x21
	TagBoolean          = 0x22
	TagEnum             = 0x23
	TagTextWithoutLang  = 0x41
	TagNameWithoutLang  = 0x42
	TagKeyword          = 0x44
	TagURI              = 0x45
	TagURIScheme        = 0x46
	TagCharset          = 0x47
	TagNaturalLang      = 0x48
	TagMimeMediaType    = 0x49
)

// Server is an IPP proxy server
type Server struct {
	listenAddr string
	cupsClient CUPSClient
	log        zerolog.Logger

	mu       sync.RWMutex
	printers map[string]PrinterConfig
}

type target struct {
	printer PrinterConfig
	uri     string
}

// CUPSClient interface for forwarding jobs
type CUPSClient interface {
	PrintJob(printerName string, document io.Reader, jobName string, options map[string]string) (int, error)
	GetJobAttributes(jobID int) (map[string]interface{}, error)
	CancelJob(jobID int) error
}

// PrinterConfig holds printer information for advertising
type PrinterConfig struct {
	Name           string
	MakeModel      string
	Location       string
	Color          bool
	Duplex         bool
	Resolutions    []int
	MediaSupported []string
	MediaReady     []string
	MediaDefault   string
}

// NewServer creates a new IPP server
func NewServer(listenAddr string, cupsClient CUPSClient, log zerolog.Logger) *Server {
	return &Server{
		listenAddr: listenAddr,
		cupsClient: cupsClient,
		log:        log.With().Str("component", "ipp-server").Logger(),
		printers:   map[string]PrinterConfig{},
	}
}

func (s *Server) SetPrinters(printers []PrinterConfig) {
	served := make(map[string]PrinterConfig, len(printers))
	for _, p := range printers {
		served[p.Name] = p
	}
	s.mu.Lock()
	s.printers = served
	s.mu.Unlock()
}

func (s *Server) printerFor(name string) (PrinterConfig, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if name == "" && len(s.printers) == 1 {
		for _, only := range s.printers {
			return only, true
		}
	}
	p, ok := s.printers[name]
	return p, ok
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/printers/", s.handlePrinter)
	return mux
}

// ListenAndServe starts the IPP server
func (s *Server) ListenAndServe() error {
	s.log.Info().Str("addr", s.listenAddr).Msg("starting IPP server")
	return http.ListenAndServe(s.listenAddr, s.Handler())
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("AirPrint Bridge IPP Server"))
		return
	}
	s.handleIPP(w, r, "")
}

func (s *Server) handlePrinter(w http.ResponseWriter, r *http.Request) {
	// Extract printer name from path /printers/<name>
	path := strings.TrimPrefix(r.URL.Path, "/printers/")
	printerName := strings.Split(path, "/")[0]
	s.handleIPP(w, r, printerName)
}

func (s *Server) handleIPP(w http.ResponseWriter, r *http.Request, printerName string) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Read the IPP request
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.log.Error().Err(err).Msg("failed to read request body")
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	if len(body) < 8 {
		s.log.Error().Msg("request too short")
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	// Parse IPP header
	version := binary.BigEndian.Uint16(body[0:2])
	operation := binary.BigEndian.Uint16(body[2:4])
	requestID := binary.BigEndian.Uint32(body[4:8])

	s.log.Debug().
		Uint16("version", version).
		Uint16("operation", operation).
		Uint32("request_id", requestID).
		Str("printer", printerName).
		Msg("received IPP request")

	printer, ok := s.printerFor(printerName)
	if !ok {
		s.log.Warn().Str("printer", printerName).Uint16("operation", operation).Msg("no such printer")
		w.Header().Set("Content-Type", "application/ipp")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.buildErrorResponse(requestID, StatusClientErrorNotFound))
		return
	}
	t := target{printer: printer, uri: fmt.Sprintf("ipp://%s/printers/%s", r.Host, printer.Name)}

	var response []byte
	switch operation {
	case OpGetPrinterAttributes:
		response = s.handleGetPrinterAttributes(requestID, t)
	case OpPrintJob:
		response = s.handlePrintJob(requestID, t, body)
	case OpValidateJob:
		response = s.handleValidateJob(requestID)
	case OpGetJobs:
		response = s.handleGetJobs(requestID)
	case OpGetJobAttributes:
		response = s.handleGetJobAttributes(requestID, body)
	case OpCancelJob:
		response = s.handleCancelJob(requestID, body)
	default:
		s.log.Warn().Uint16("operation", operation).Msg("unsupported operation")
		response = s.buildErrorResponse(requestID, StatusClientErrorBadRequest)
	}

	w.Header().Set("Content-Type", "application/ipp")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(response)
}

func (s *Server) handleGetPrinterAttributes(requestID uint32, t target) []byte {
	s.log.Debug().Str("printer", t.printer.Name).Msg("handling Get-Printer-Attributes")

	buf := &bytes.Buffer{}

	// IPP header
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200)) // version 2.0
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	// Operation attributes
	_ = buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	// Printer attributes
	_ = buf.WriteByte(TagPrinterAttrs)

	// Required AirPrint attributes
	s.writeAttribute(buf, TagURI, "printer-uri-supported", t.uri)
	s.writeAttribute(buf, TagKeyword, "uri-security-supported", "none")
	s.writeAttribute(buf, TagKeyword, "uri-authentication-supported", "none")
	s.writeAttribute(buf, TagNameWithoutLang, "printer-name", t.printer.Name)
	s.writeAttribute(buf, TagEnum, "printer-state", int32(3)) // idle
	s.writeAttribute(buf, TagKeyword, "printer-state-reasons", "none")
	s.writeAttribute(buf, TagKeyword, "ipp-versions-supported", "2.0")
	s.writeAttribute(buf, TagKeyword, "operations-supported", "") // We'll add these specially
	s.writeOperationsSupported(buf)

	s.writeAttribute(buf, TagMimeMediaType, "document-format-supported", "image/urf")
	s.writeAttributeMulti(buf, TagMimeMediaType, "document-format-supported", []string{
		"application/pdf",
		"image/jpeg",
		"image/png",
	})
	s.writeAttribute(buf, TagMimeMediaType, "document-format-default", "image/urf")

	s.writeAttribute(buf, TagBoolean, "printer-is-accepting-jobs", true)
	s.writeAttribute(buf, TagInteger, "queued-job-count", int32(0))
	s.writeAttribute(buf, TagKeyword, "pdl-override-supported", "attempted")

	makeModel := t.printer.MakeModel
	if makeModel == "" {
		makeModel = t.printer.Name
	}
	s.writeAttribute(buf, TagNameWithoutLang, "printer-make-and-model", makeModel)

	location := t.printer.Location
	if location == "" {
		location = "Local"
	}
	s.writeAttribute(buf, TagTextWithoutLang, "printer-location", location)

	s.writeAttribute(buf, TagBoolean, "color-supported", t.printer.Color)

	// Media sizes from actual printer
	// Prefer media-ready (what's loaded) over media-supported (all possible)
	mediaList := t.printer.MediaReady
	if len(mediaList) == 0 {
		mediaList = t.printer.MediaSupported
	}

	mediaDefault := t.printer.MediaDefault
	if mediaDefault == "" && len(mediaList) > 0 {
		mediaDefault = mediaList[0]
	}

	if mediaDefault != "" {
		s.writeAttribute(buf, TagKeyword, "media-default", mediaDefault)
	}
	if len(mediaList) > 0 {
		s.writeAttribute(buf, TagKeyword, "media-supported", mediaList[0])
		if len(mediaList) > 1 {
			s.writeAttributeMulti(buf, TagKeyword, "media-supported", mediaList[1:])
		}
	}

	// Sides
	if t.printer.Duplex {
		s.writeAttribute(buf, TagKeyword, "sides-supported", "one-sided")
		s.writeAttributeMulti(buf, TagKeyword, "sides-supported", []string{
			"two-sided-long-edge",
			"two-sided-short-edge",
		})
		s.writeAttribute(buf, TagKeyword, "sides-default", "one-sided")
	} else {
		s.writeAttribute(buf, TagKeyword, "sides-supported", "one-sided")
		s.writeAttribute(buf, TagKeyword, "sides-default", "one-sided")
	}

	// URF capabilities - build from printer info
	urfCaps := []string{"V1.4", "DM1"}
	if t.printer.Color {
		urfCaps = append(urfCaps, "SRGB24")
	} else {
		urfCaps = append(urfCaps, "W8")
	}
	if len(t.printer.Resolutions) > 0 {
		urfCaps = append(urfCaps, fmt.Sprintf("RS%d", t.printer.Resolutions[0]))
	} else {
		urfCaps = append(urfCaps, "RS300")
	}

	s.writeAttribute(buf, TagKeyword, "urf-supported", urfCaps[0])
	if len(urfCaps) > 1 {
		s.writeAttributeMulti(buf, TagKeyword, "urf-supported", urfCaps[1:])
	}

	// End
	_ = buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) handlePrintJob(requestID uint32, t target, body []byte) []byte {
	s.log.Info().Str("printer", t.printer.Name).Msg("handling Print-Job")

	// Find where attributes end and document begins
	docStart := s.findDocumentStart(body)
	if docStart < 0 {
		s.log.Error().Msg("could not find document in print job")
		return s.buildErrorResponse(requestID, StatusClientErrorBadRequest)
	}

	document := bytes.NewReader(body[docStart:])

	// Forward to CUPS
	jobID, err := s.cupsClient.PrintJob(t.printer.Name, document, "AirPrint Job", nil)
	if err != nil {
		s.log.Error().Err(err).Msg("failed to forward job to CUPS")
		return s.buildErrorResponse(requestID, StatusServerErrorInternalError)
	}

	s.log.Info().Int("job_id", jobID).Msg("job forwarded to CUPS")

	// Build success response
	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	buf.WriteByte(TagJobAttrs)
	s.writeAttribute(buf, TagInteger, "job-id", int32(jobID))
	s.writeAttribute(buf, TagURI, "job-uri", fmt.Sprintf("%s/jobs/%d", t.uri, jobID))
	s.writeAttribute(buf, TagEnum, "job-state", int32(3)) // pending

	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) handleValidateJob(requestID uint32) []byte {
	s.log.Debug().Msg("handling Validate-Job")

	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) handleGetJobs(requestID uint32) []byte {
	s.log.Debug().Msg("handling Get-Jobs")

	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	// No jobs to report for now
	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) handleGetJobAttributes(requestID uint32, _ []byte) []byte {
	s.log.Debug().Msg("handling Get-Job-Attributes")

	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	buf.WriteByte(TagJobAttrs)
	s.writeAttribute(buf, TagEnum, "job-state", int32(9)) // completed
	s.writeAttribute(buf, TagKeyword, "job-state-reasons", "job-completed-successfully")

	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) handleCancelJob(requestID uint32, _ []byte) []byte {
	s.log.Debug().Msg("handling Cancel-Job")

	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, uint16(StatusOK))
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) buildErrorResponse(requestID uint32, status uint16) []byte {
	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, status)
	_ = binary.Write(buf, binary.BigEndian, requestID)

	buf.WriteByte(TagOperationAttrs)
	s.writeAttribute(buf, TagCharset, "attributes-charset", "utf-8")
	s.writeAttribute(buf, TagNaturalLang, "attributes-natural-language", "en-us")

	buf.WriteByte(TagEnd)

	return buf.Bytes()
}

func (s *Server) writeAttribute(buf *bytes.Buffer, tag byte, name string, value interface{}) {
	_ = buf.WriteByte(tag)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(name)))
	_, _ = buf.WriteString(name)

	switch v := value.(type) {
	case string:
		_ = binary.Write(buf, binary.BigEndian, uint16(len(v)))
		_, _ = buf.WriteString(v)
	case int32:
		_ = binary.Write(buf, binary.BigEndian, uint16(4))
		_ = binary.Write(buf, binary.BigEndian, v)
	case bool:
		_ = binary.Write(buf, binary.BigEndian, uint16(1))
		if v {
			_ = buf.WriteByte(1)
		} else {
			_ = buf.WriteByte(0)
		}
	}
}

func (s *Server) writeAttributeMulti(buf *bytes.Buffer, tag byte, _ string, values []string) {
	for _, v := range values {
		_ = buf.WriteByte(tag)
		_ = binary.Write(buf, binary.BigEndian, uint16(0)) // empty name = additional value
		_ = binary.Write(buf, binary.BigEndian, uint16(len(v)))
		_, _ = buf.WriteString(v)
	}
}

func (s *Server) writeOperationsSupported(buf *bytes.Buffer) {
	ops := []int32{
		OpPrintJob,
		OpValidateJob,
		OpGetJobAttributes,
		OpGetJobs,
		OpGetPrinterAttributes,
		OpCancelJob,
	}

	// First value with name
	_ = buf.WriteByte(TagEnum)
	name := "operations-supported"
	_ = binary.Write(buf, binary.BigEndian, uint16(len(name)))
	_, _ = buf.WriteString(name)
	_ = binary.Write(buf, binary.BigEndian, uint16(4))
	_ = binary.Write(buf, binary.BigEndian, ops[0])

	// Additional values without name
	for _, op := range ops[1:] {
		_ = buf.WriteByte(TagEnum)
		_ = binary.Write(buf, binary.BigEndian, uint16(0))
		_ = binary.Write(buf, binary.BigEndian, uint16(4))
		_ = binary.Write(buf, binary.BigEndian, op)
	}
}

func (s *Server) findDocumentStart(body []byte) int {
	// IPP attributes end with TagEnd (0x03)
	// Document data follows immediately after
	for i := 8; i < len(body); i++ {
		if body[i] == TagEnd {
			return i + 1
		}
	}
	return -1
}
