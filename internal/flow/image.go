package flow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"

	xdraw "golang.org/x/image/draw"
)

const (
	// DefaultJevScreenMaxEdge is the longest edge sent to JEV (keeps 1080x2400 at 576x1280, inside 280..1568).
	DefaultJevScreenMaxEdge = 1280
	// DefaultJevJPEGQuality is the JPEG encoding quality for JEV screen observations.
	DefaultJevJPEGQuality = 80
)

// EncodedScreen holds a screenshot in both full-resolution form and JEV-scaled JPEG form.
type EncodedScreen struct {
	Source       image.Image
	SourceWidth  int
	SourceHeight int
	Image        *JevImage
}

// EncodeJevScreen scales img proportionally to fit within maxEdge (<= JevImageMaxEdge)
// while keeping both sides inside 280..1568 px when possible, and encodes it as JPEG.
func EncodeJevScreen(img image.Image, maxEdge int) (*EncodedScreen, error) {
	if img == nil {
		return nil, &JevError{Code: JevErrImageInvalid, Message: "screenshot image is nil"}
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, &JevError{Code: JevErrImageInvalid, Message: fmt.Sprintf("invalid screenshot dimensions %dx%d", srcW, srcH)}
	}
	if maxEdge <= 0 || maxEdge > JevImageMaxEdge {
		maxEdge = DefaultJevScreenMaxEdge
	}

	dstW, dstH := fitJevDimensions(srcW, srcH, maxEdge)
	if dstW < JevImageMinEdge || dstH < JevImageMinEdge || dstW > JevImageMaxEdge || dstH > JevImageMaxEdge {
		return nil, &JevError{
			Code:    JevErrImageSize,
			Message: fmt.Sprintf("cannot scale %dx%d into %d..%d px (got %dx%d)", srcW, srcH, JevImageMinEdge, JevImageMaxEdge, dstW, dstH),
		}
	}

	var target image.Image = img
	if dstW != srcW || dstH != srcH || b.Min.X != 0 || b.Min.Y != 0 {
		dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		xdraw.BiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Over, nil)
		target = dst
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, target, &jpeg.Options{Quality: DefaultJevJPEGQuality}); err != nil {
		return nil, fmt.Errorf("encode JEV JPEG: %w", err)
	}
	return &EncodedScreen{
		Source:       img,
		SourceWidth:  srcW,
		SourceHeight: srcH,
		Image: &JevImage{
			Data:   buf.Bytes(),
			Format: "jpg",
			Width:  dstW,
			Height: dstH,
		},
	}, nil
}

func fitJevDimensions(srcW, srcH, maxEdge int) (int, int) {
	longSide := srcW
	if srcH > longSide {
		longSide = srcH
	}
	dstW, dstH := srcW, srcH
	if longSide > maxEdge {
		scale := float64(maxEdge) / float64(longSide)
		dstW = int(math.Round(float64(srcW) * scale))
		dstH = int(math.Round(float64(srcH) * scale))
	}
	shortSide := dstW
	if dstH < shortSide {
		shortSide = dstH
	}
	if shortSide < JevImageMinEdge {
		srcShort := srcW
		if srcH < srcShort {
			srcShort = srcH
		}
		if srcShort > 0 {
			scale := float64(JevImageMinEdge) / float64(srcShort)
			candW := int(math.Round(float64(srcW) * scale))
			candH := int(math.Round(float64(srcH) * scale))
			if candW <= JevImageMaxEdge && candH <= JevImageMaxEdge {
				dstW, dstH = candW, candH
			}
		}
	}
	return dstW, dstH
}

// ProductScreenshot describes a saved full-resolution PNG product anchor frame.
type ProductScreenshot struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Step   int    `json:"step"`
}

// EncodePNG encodes img losslessly as PNG and returns the bytes and lowercase hex SHA-256.
func EncodePNG(img image.Image) ([]byte, string, int, int, error) {
	if img == nil {
		return nil, "", 0, 0, fmt.Errorf("image is nil")
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, "", 0, 0, fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, "", 0, 0, fmt.Errorf("encode PNG: %w", err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), w, h, nil
}

// SaveProductScreenshot encodes the full-resolution frame losslessly as PNG, computes its
// lowercase hex SHA-256, and writes <runDir>/item-<n>-product.png with 0600 permissions.
func SaveProductScreenshot(runDir string, itemIndex, step int, img image.Image) (ProductScreenshot, error) {
	if runDir == "" {
		return ProductScreenshot{}, fmt.Errorf("runDir is required to save product screenshot")
	}
	if step < 1 {
		return ProductScreenshot{}, fmt.Errorf("product screenshot step must be >= 1; got %d", step)
	}
	data, hash, w, h, err := EncodePNG(img)
	if err != nil {
		return ProductScreenshot{}, err
	}
	fileName := fmt.Sprintf("item-%d-product.png", itemIndex)
	if err := writeSecretFile(filepath.Join(runDir, fileName), data); err != nil {
		return ProductScreenshot{}, err
	}
	return ProductScreenshot{
		File:   fileName,
		SHA256: hash,
		Width:  w,
		Height: h,
		Step:   step,
	}, nil
}

func writeSecretFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// TapCrop is a square crop of the raw screenshot with a red ring around the tap point.
type TapCrop struct {
	Image *JevImage
	Rect  image.Rectangle
}

// CropAroundPoint cuts a square crop around ratio (at least 280 px when the image allows),
// draws a red ring at the target point, and encodes it as PNG for JEV visual risk checks.
func CropAroundPoint(img image.Image, ratio RatioPoint) (*TapCrop, error) {
	if img == nil {
		return nil, &JevError{Code: JevErrImageInvalid, Message: "screenshot is nil for visual tap check"}
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	short := w
	if h < short {
		short = h
	}
	if short < JevImageMinEdge {
		return nil, &JevError{Code: JevErrImageSize, Message: fmt.Sprintf("screen too small (%dx%d) for crop", w, h)}
	}
	side := int(math.Round(float64(short) * 0.42))
	if side < JevImageMinEdge {
		side = JevImageMinEdge
	}
	if side > short {
		side = short
	}
	if side > JevImageMaxEdge {
		side = JevImageMaxEdge
	}

	px := int(math.Round(ratio.X * float64(w)))
	py := int(math.Round(ratio.Y * float64(h)))
	left := px - side/2
	if left < 0 {
		left = 0
	}
	if left > w-side {
		left = w - side
	}
	top := py - side/2
	if top < 0 {
		top = 0
	}
	if top > h-side {
		top = h - side
	}

	crop := image.NewRGBA(image.Rect(0, 0, side, side))
	xdraw.Copy(crop, crop.Bounds().Min, img, image.Rect(b.Min.X+left, b.Min.Y+top, b.Min.X+left+side, b.Min.Y+top+side), xdraw.Src, nil)

	radius := math.Round(float64(side) * 0.12)
	thickness := math.Max(3, math.Round(float64(side)*0.012))
	drawRedRing(crop, float64(px-left), float64(py-top), radius, thickness)

	var buf bytes.Buffer
	if err := png.Encode(&buf, crop); err != nil {
		return nil, fmt.Errorf("encode crop PNG: %w", err)
	}
	return &TapCrop{
		Image: &JevImage{
			Data:   buf.Bytes(),
			Format: "png",
			Width:  side,
			Height: side,
		},
		Rect: image.Rect(left, top, left+side, top+side),
	}, nil
}

func drawRedRing(dst *image.RGBA, cx, cy, radius, thickness float64) {
	outer := radius + thickness/2
	inner := math.Max(0, radius-thickness/2)
	b := dst.Bounds()
	minY := max(b.Min.Y, int(math.Floor(cy-outer)))
	maxY := min(b.Max.Y-1, int(math.Ceil(cy+outer)))
	minX := max(b.Min.X, int(math.Floor(cx-outer)))
	maxX := min(b.Max.X-1, int(math.Ceil(cx+outer)))
	ringColor := color.RGBA{R: 255, G: 0, B: 64, A: 255}
	for y := minY; y <= maxY; y++ {
		for x := minX; x <= maxX; x++ {
			dist := math.Hypot(float64(x)-cx, float64(y)-cy)
			if dist <= outer && dist >= inner {
				dst.SetRGBA(x, y, ringColor)
			}
		}
	}
}

// IsBlackImage reports whether img is effectively solid black (e.g. phone screen is off).
func IsBlackImage(img image.Image) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	const samples = 12
	for sy := 0; sy < samples; sy++ {
		y := b.Min.Y + (sy*2+1)*h/(samples*2)
		for sx := 0; sx < samples; sx++ {
			x := b.Min.X + (sx*2+1)*w/(samples*2)
			r, g, bl, _ := img.At(x, y).RGBA()
			// RGBA() returns 16-bit channels; > 16<<8 means > ~16/255 brightness.
			if r > 16<<8 || g > 16<<8 || bl > 16<<8 {
				return false
			}
		}
	}
	return true
}
