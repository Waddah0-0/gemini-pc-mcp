package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type captureTestPlatform struct {
	platform.Platform
	result *platform.ScreenCaptureResult
}

func (p captureTestPlatform) CaptureScreen(context.Context, platform.ScreenCaptureOptions) (*platform.ScreenCaptureResult, error) {
	return p.result, nil
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestScreenCaptureContentIncludesImageAndTemporaryPath(t *testing.T) {
	jpeg := testJPEG(t)
	imagePath := "/tmp/gemini-pc-screen-test.jpg"
	content := screenCaptureContent(&platform.ScreenCaptureResult{
		JPEG:     jpeg,
		MIMEType: "image/jpeg",
	}, imagePath, "Settings\nNetwork", nil)
	if len(content) != 2 {
		t.Fatalf("got %d content blocks, want a path and image", len(content))
	}
	pathContent, ok := content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(pathContent.Text, imagePath) || !strings.Contains(pathContent.Text, "OCR text:\nSettings\nNetwork") {
		t.Fatalf("first content block should provide the temporary path and OCR text, got %#v", content[0])
	}
	imageContent, ok := content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("second content block should be an image, got %#v", content[1])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("image block did not preserve JPEG content: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}

	wire, err := json.Marshal(&mcp.CallToolResult{Content: content})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     []byte `json:"data"`
			MIMEType string `json:"mimeType"`
		} `json:"content"`
	}
	if err := json.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 2 {
		t.Fatalf("wire result has %d content blocks, want path and image", len(result.Content))
	}
	if result.Content[0].Type != "text" ||
		!strings.Contains(result.Content[0].Text, imagePath) ||
		!strings.Contains(result.Content[0].Text, "OCR text:\nSettings\nNetwork") {
		t.Fatalf("wire result should include the temporary path and OCR text, got %#v", result.Content[0])
	}
	got := result.Content[1]
	if got.Type != "image" || got.MIMEType != "image/jpeg" || !bytes.Equal(got.Data, jpeg) {
		t.Fatalf("wire result should contain the JPEG image block, got %#v", got)
	}
}

func TestScreenCaptureContentReportsOCRErrors(t *testing.T) {
	content := screenCaptureContent(&platform.ScreenCaptureResult{
		JPEG:     testJPEG(t),
		MIMEType: "image/jpeg",
	}, "/tmp/capture.jpg", "", errors.New("Tesseract OCR unavailable"))
	text, ok := content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(text.Text, "OCR error: Tesseract OCR unavailable") {
		t.Fatalf("OCR failure should be explicit in the tool response, got %#v", content[0])
	}
}

func TestRecognizeScreenTextReportsMissingTesseract(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := recognizeScreenText(t.Context(), testJPEG(t))
	if err == nil || !strings.Contains(err.Error(), "Tesseract OCR unavailable") {
		t.Fatalf("expected a clear missing-Tesseract error, got %v", err)
	}
}

func TestScreenCaptureReturnsImageBlockOverMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	jpeg := testJPEG(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	registerScreenCapture(srv, tools.Dependencies{
		Policy: pol,
		Platform: captureTestPlatform{result: &platform.ScreenCaptureResult{
			JPEG:     jpeg,
			MIMEType: "image/jpeg",
		}},
	}, &captureState{})

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("screen_capture returned an error: %#v", result)
	}
	if len(result.Content) != 2 {
		t.Fatalf("MCP response has %d content blocks, want path and image", len(result.Content))
	}
	pathContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first MCP response block is %T, want *mcp.TextContent", result.Content[0])
	}
	path, _, found := strings.Cut(strings.TrimPrefix(pathContent.Text, "Screenshot saved to temporary file: "), ". Use fs_read")
	if !found {
		t.Fatalf("MCP text block does not include a usable temporary path: %q", pathContent.Text)
	}
	defer os.Remove(path)
	savedJPEG, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(savedJPEG, jpeg) {
		t.Fatal("temporary screenshot file does not match the captured JPEG")
	}
	imageContent, ok := result.Content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("MCP response block is %T, want *mcp.ImageContent", result.Content[1])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("MCP image block changed in transit: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}
}
