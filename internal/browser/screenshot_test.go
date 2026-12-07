package browser

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/chromedp/cdproto/page"
)

func TestFullPageClip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		width       float64
		height      float64
		scale       float64
		wantWidth   float64
		wantHeight  float64
		wantClipped bool
	}{
		{name: "page under both caps", width: 1280, height: 1000, scale: 1, wantWidth: 1280, wantHeight: 1000},
		{name: "tall page clipped to the height cap", width: 100, height: 20000, scale: 1, wantWidth: 100, wantHeight: maxScreenshotCSSHeight, wantClipped: true},
		{name: "pixel budget binds before the height cap", width: 800, height: 20000, scale: 1, wantWidth: 800, wantHeight: 15000, wantClipped: true},
		{name: "device scale counts in both sides", width: 390, height: 20000, scale: 3, wantWidth: 390, wantHeight: 3418, wantClipped: true},
		{name: "page wider than the budget narrows the clip", width: 13000000, height: 5, scale: 1, wantWidth: 12000000, wantHeight: 1, wantClipped: true},
		{name: "fractional size is floored", width: 800.7, height: 1000.9, scale: 1, wantWidth: 800, wantHeight: 1000},
		{name: "empty page is one pixel", width: 0, height: 0, scale: 1, wantWidth: 1, wantHeight: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			clip, clipped := fullPageClip(tt.width, tt.height, tt.scale)
			if clip.Width != tt.wantWidth || clip.Height != tt.wantHeight {
				t.Fatalf("fullPageClip(%v, %v, %v) = %vx%v, want %vx%v", tt.width, tt.height, tt.scale, clip.Width, clip.Height, tt.wantWidth, tt.wantHeight)
			}
			if clip.Scale != 1 || clip.X != 0 || clip.Y != 0 {
				t.Fatalf("clip origin or scale = (%v, %v) scale %v, want (0, 0) scale 1", clip.X, clip.Y, clip.Scale)
			}
			if clipped != tt.wantClipped {
				t.Fatalf("clipped = %t, want %t", clipped, tt.wantClipped)
			}
			if clip.Width*clip.Height*tt.scale*tt.scale > maxScreenshotDevicePixels {
				t.Fatalf("clip %vx%v at scale %v exceeds %d device pixels", clip.Width, clip.Height, tt.scale, maxScreenshotDevicePixels)
			}
		})
	}
}

// fakeCapture returns a screenshotCapture that records the clip it was given and answers with data or err.
func fakeCapture(data []byte, err error, clips *[]*page.Viewport) screenshotCapture {
	return func(_ context.Context, clip *page.Viewport) ([]byte, error) {
		*clips = append(*clips, clip)
		return data, err
	}
}

func TestCaptureFullPage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		width        float64
		height       float64
		scale        float64
		data         []byte
		captureErr   error
		wantBytes    int
		wantNilBytes bool
		wantWarnings []string
		wantErr      bool
	}{
		{
			name:      "capture under the caps keeps the bytes",
			width:     800,
			height:    600,
			scale:     1,
			data:      []byte("png"),
			wantBytes: 3,
		},
		{
			name:         "clipped capture warns with the clip size",
			width:        800,
			height:       20000,
			scale:        1,
			data:         []byte("png"),
			wantBytes:    3,
			wantWarnings: []string{"screenshot clipped to 800x15000 CSS px"},
		},
		{
			name:         "PNG at the byte cap is kept",
			width:        800,
			height:       600,
			scale:        1,
			data:         make([]byte, maxScreenshotBytes),
			wantBytes:    maxScreenshotBytes,
			wantWarnings: nil,
		},
		{
			name:         "PNG above the byte cap is dropped",
			width:        800,
			height:       600,
			scale:        1,
			data:         make([]byte, maxScreenshotBytes+1),
			wantNilBytes: true,
			wantWarnings: []string{"screenshot exceeds 24 MiB and was omitted"},
		},
		{
			name:         "clip and byte cap warn in order",
			width:        800,
			height:       20000,
			scale:        1,
			data:         make([]byte, maxScreenshotBytes+1),
			wantNilBytes: true,
			wantWarnings: []string{"screenshot clipped to 800x15000 CSS px", "screenshot exceeds 24 MiB and was omitted"},
		},
		{
			name:       "capture error is returned",
			width:      800,
			height:     600,
			scale:      1,
			captureErr: errors.New("capture failed"),
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var clips []*page.Viewport
			got, warnings, err := captureFullPage(t.Context(), tt.width, tt.height, tt.scale, fakeCapture(tt.data, tt.captureErr, &clips))
			if tt.wantErr {
				if !errors.Is(err, tt.captureErr) {
					t.Fatalf("captureFullPage() error = %v, want %v", err, tt.captureErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("captureFullPage() error = %v", err)
			}
			if len(clips) != 1 || clips[0] == nil {
				t.Fatalf("capture received %d clips, want one non-nil clip", len(clips))
			}
			if tt.wantNilBytes {
				if got != nil {
					t.Fatalf("bytes = %d, want nil for a dropped PNG", len(got))
				}
			} else if len(got) != tt.wantBytes {
				t.Fatalf("bytes = %d, want %d", len(got), tt.wantBytes)
			}
			if !slices.Equal(warnings, tt.wantWarnings) {
				t.Fatalf("warnings = %q, want %q", warnings, tt.wantWarnings)
			}
		})
	}
}
