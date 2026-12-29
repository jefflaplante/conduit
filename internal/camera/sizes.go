package camera

import (
	"bytes"
	"image"
	"image/jpeg"
	"slices"
)

// Widths are the widths a picture can be asked for in, beside its own.
var Widths = []int{320, 640, 1280}

// SharpWidths are the widths a sharp picture can be asked for in.
var SharpWidths = []int{1280, 1920, 2560, 3840}

const (
	// maxScalePixels bounds the pictures that are decoded: 8K.
	maxScalePixels = 7680 * 4320
	scaleQuality   = 80
)

// scaled returns the camera's picture p at a width, made once per picture.
// A picture that is no wider, or cannot be read, is returned as it is.
func (s *Service) scaled(id string, p Picture, width int) []byte {
	if !slices.Contains(Widths, width) {
		return p.Data
	}
	k := s.keep
	find := func() ([]byte, bool) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if e := k.shots[id]; e != nil && e.at.Equal(p.At) {
			d, ok := e.sized[width]
			return d, ok
		}
		return nil, false
	}
	if d, ok := find(); ok {
		return d
	}
	// One at a time: decoding is the gateway's only heavy work here.
	s.scaleMu.Lock()
	defer s.scaleMu.Unlock()
	if d, ok := find(); ok {
		return d
	}
	small, ok := scaleJPEG(p.Data, width)
	if !ok {
		small = p.Data
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if e := k.shots[id]; e != nil && e.at.Equal(p.At) {
		if e.sized == nil {
			e.sized = map[int][]byte{}
		}
		e.sized[width] = small
		k.trimLocked(e)
	}
	return small
}

// scaleJPEG scales a JPEG down to width, keeping its shape. ok is false
// when it is no wider than that, too large, or not a picture this reads.
func scaleJPEG(data []byte, width int) (out []byte, ok bool) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= width || cfg.Height <= 0 || cfg.Width*cfg.Height > maxScalePixels {
		return nil, false
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	src, isYCC := img.(*image.YCbCr)
	if !isYCC {
		return nil, false
	}
	height := max(1, (cfg.Height*width+cfg.Width/2)/cfg.Width)
	dst := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
	b := src.Bounds()
	shrink(dst.Y, dst.YStride, width, height, src.Y[src.YOffset(b.Min.X, b.Min.Y):], src.YStride, b.Dx(), b.Dy())
	cw, ch := (width+1)/2, (height+1)/2
	sw, sh := chromaSize(src)
	c := src.COffset(b.Min.X, b.Min.Y)
	shrink(dst.Cb, dst.CStride, cw, ch, src.Cb[c:], src.CStride, sw, sh)
	shrink(dst.Cr, dst.CStride, cw, ch, src.Cr[c:], src.CStride, sw, sh)
	var buf bytes.Buffer
	if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: scaleQuality}) != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func chromaSize(m *image.YCbCr) (w, h int) {
	w, h = m.Bounds().Dx(), m.Bounds().Dy()
	switch m.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		w = (w + 1) / 2
	case image.YCbCrSubsampleRatio420:
		w, h = (w+1)/2, (h+1)/2
	case image.YCbCrSubsampleRatio440:
		h = (h + 1) / 2
	case image.YCbCrSubsampleRatio411:
		w = (w + 3) / 4
	case image.YCbCrSubsampleRatio410:
		w, h = (w+3)/4, (h+1)/2
	}
	return w, h
}

// shrink averages each block of the source plane into one sample. A
// plane that is smaller than the target repeats samples instead.
func shrink(dst []byte, dstStride, dw, dh int, src []byte, srcStride, sw, sh int) {
	for y := 0; y < dh; y++ {
		y0 := y * sh / dh
		y1 := max(y0+1, (y+1)*sh/dh)
		for x := 0; x < dw; x++ {
			x0 := x * sw / dw
			x1 := max(x0+1, (x+1)*sw/dw)
			sum := 0
			for j := y0; j < y1; j++ {
				for _, v := range src[j*srcStride+x0 : j*srcStride+x1] {
					sum += int(v)
				}
			}
			n := (y1 - y0) * (x1 - x0)
			dst[y*dstStride+x] = byte((sum + n/2) / n)
		}
	}
}
