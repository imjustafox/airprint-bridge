package ipp

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

type recordingCUPS struct {
	mu   sync.Mutex
	jobs map[string][]byte
}

func (c *recordingCUPS) PrintJob(printerName string, document io.Reader, _ string, _ map[string]string) (int, error) {
	data, err := io.ReadAll(document)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs == nil {
		c.jobs = map[string][]byte{}
	}
	c.jobs[printerName] = data
	return 7, nil
}

func (c *recordingCUPS) GetJobAttributes(int) (map[string]interface{}, error) { return nil, nil }
func (c *recordingCUPS) CancelJob(int) error                                  { return nil }

func ippRequest(operation uint16, document []byte) []byte {
	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.BigEndian, uint16(0x0200))
	_ = binary.Write(buf, binary.BigEndian, operation)
	_ = binary.Write(buf, binary.BigEndian, uint32(1))
	buf.WriteByte(TagOperationAttrs)
	buf.WriteByte(TagEnd)
	buf.Write(document)
	return buf.Bytes()
}

func post(t *testing.T, server *httptest.Server, path string, body []byte) []byte {
	t.Helper()
	resp, err := http.Post(server.URL+path, "application/ipp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func status(response []byte) uint16 {
	return binary.BigEndian.Uint16(response[2:4])
}

func newTestServer(cups CUPSClient, printers ...PrinterConfig) (*Server, *httptest.Server) {
	s := NewServer(":8631", cups, zerolog.Nop())
	s.SetPrinters(printers)
	return s, httptest.NewServer(s.Handler())
}

func TestPrintJobGoesToThePrinterInThePath(t *testing.T) {
	cups := &recordingCUPS{}
	_, server := newTestServer(cups, PrinterConfig{Name: "Shipping"}, PrinterConfig{Name: "Barcodes"})
	defer server.Close()

	response := post(t, server, "/printers/Barcodes", ippRequest(OpPrintJob, []byte("^XA^XZ")))

	if got := status(response); got != StatusOK {
		t.Fatalf("status = %#04x, want OK", got)
	}
	if got := string(cups.jobs["Barcodes"]); got != "^XA^XZ" {
		t.Fatalf("Barcodes received %q", got)
	}
	if _, ok := cups.jobs["Shipping"]; ok {
		t.Fatal("the job also went to Shipping")
	}
}

func TestUnknownPrinterIsNotFound(t *testing.T) {
	cups := &recordingCUPS{}
	_, server := newTestServer(cups, PrinterConfig{Name: "Shipping"})
	defer server.Close()

	response := post(t, server, "/printers/Nope", ippRequest(OpPrintJob, []byte("x")))

	if got := status(response); got != StatusClientErrorNotFound {
		t.Fatalf("status = %#04x, want not-found", got)
	}
	if len(cups.jobs) != 0 {
		t.Fatalf("a job reached CUPS: %v", cups.jobs)
	}
}

func TestRootServesTheOnlyPrinter(t *testing.T) {
	cups := &recordingCUPS{}
	_, server := newTestServer(cups, PrinterConfig{Name: "Shipping"})
	defer server.Close()

	post(t, server, "/", ippRequest(OpPrintJob, []byte("x")))

	if _, ok := cups.jobs["Shipping"]; !ok {
		t.Fatal("the job did not reach the only printer")
	}
}

func TestRootIsAmbiguousWithSeveralPrinters(t *testing.T) {
	_, server := newTestServer(&recordingCUPS{}, PrinterConfig{Name: "Shipping"}, PrinterConfig{Name: "Barcodes"})
	defer server.Close()

	response := post(t, server, "/", ippRequest(OpGetPrinterAttributes, nil))

	if got := status(response); got != StatusClientErrorNotFound {
		t.Fatalf("status = %#04x, want not-found", got)
	}
}

func TestPrinterAttributesDescribeTheRequestedPrinter(t *testing.T) {
	_, server := newTestServer(&recordingCUPS{},
		PrinterConfig{Name: "Shipping", MakeModel: "Zebra ZPL Label Printer"},
		PrinterConfig{Name: "Barcodes", MakeModel: "DYMO LabelWriter 450"},
	)
	defer server.Close()

	response := string(post(t, server, "/printers/Barcodes", ippRequest(OpGetPrinterAttributes, nil)))

	host := strings.TrimPrefix(server.URL, "http://")
	for _, want := range []string{"DYMO LabelWriter 450", "ipp://" + host + "/printers/Barcodes"} {
		if !strings.Contains(response, want) {
			t.Errorf("response lacks %q", want)
		}
	}
	if strings.Contains(response, "Zebra") {
		t.Error("response describes the other printer")
	}
}

func TestSetPrintersReplacesTheServedSet(t *testing.T) {
	cups := &recordingCUPS{}
	s, server := newTestServer(cups, PrinterConfig{Name: "Shipping"})
	defer server.Close()

	s.SetPrinters([]PrinterConfig{{Name: "Barcodes"}})

	if got := status(post(t, server, "/printers/Shipping", ippRequest(OpPrintJob, []byte("x")))); got != StatusClientErrorNotFound {
		t.Fatalf("removed printer: status = %#04x, want not-found", got)
	}
	if got := status(post(t, server, "/printers/Barcodes", ippRequest(OpPrintJob, []byte("x")))); got != StatusOK {
		t.Fatalf("added printer: status = %#04x, want OK", got)
	}
}
