// Command fire-sixel renders the classic DOOM fire effect (as described in
// Fabien Sanglard's "How DOOM fire was done", PSX version) inside a terminal
// using Sixel graphics.
//
// Algorithm (from https://fabiensanglard.net/doom_fire_psx/):
//   - A framebuffer of values in [0, 36] covers the screen.
//   - Index 0..36 index a palette going from white through yellow/orange/red
//     down to black.
//   - The bottom row is seeded with 36 (the "source" of the fire) and never
//     updated.
//   - Each pixel's heat propagates upward with a random decay and a random
//     sideways drift.
package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	fireWidthMax  = 640
	fireHeightMax = 400
	fireMaxColor  = 36 // hottest palette index
	paletteSize   = fireMaxColor + 1
)

// firePalette is the classic 37-entry DOOM fire palette from flames.html on
// fabiensanglard.net (white -> yellow -> orange -> red -> black).
var firePalette = [paletteSize][3]uint8{
	{0x07, 0x07, 0x07}, {0x1F, 0x07, 0x07}, {0x2F, 0x0F, 0x07}, {0x47, 0x0F, 0x07},
	{0x57, 0x17, 0x07}, {0x67, 0x1F, 0x07}, {0x77, 0x1F, 0x07}, {0x8F, 0x27, 0x07},
	{0x9F, 0x2F, 0x07}, {0xAF, 0x3F, 0x07}, {0xBF, 0x47, 0x07}, {0xC7, 0x47, 0x07},
	{0xDF, 0x4F, 0x07}, {0xDF, 0x57, 0x07}, {0xDF, 0x57, 0x07}, {0xD7, 0x5F, 0x07},
	{0xD7, 0x5F, 0x07}, {0xD7, 0x67, 0x0F}, {0xCF, 0x6F, 0x0F}, {0xCF, 0x77, 0x0F},
	{0xCF, 0x7F, 0x0F}, {0xCF, 0x87, 0x17}, {0xC7, 0x87, 0x17}, {0xC7, 0x8F, 0x17},
	{0xC7, 0x97, 0x1F}, {0xBF, 0x9F, 0x1F}, {0xBF, 0x9F, 0x1F}, {0xBF, 0xA7, 0x27},
	{0xBF, 0xA7, 0x27}, {0xBF, 0xAF, 0x2F}, {0xB7, 0xAF, 0x2F}, {0xB7, 0xB7, 0x2F},
	{0xB7, 0xB7, 0x37}, {0xCF, 0xCF, 0x6F}, {0xDF, 0xDF, 0x9F}, {0xEF, 0xEF, 0xC7},
	{0xFF, 0xFF, 0xFF},
}

// bluePalette goes white -> light blue -> blue -> deep blue -> black,
// interpolated through the stops below.
var bluePalette = buildGradient([]gradientStop{
	{0.00, [3]uint8{255, 255, 255}}, // white hot
	{0.20, [3]uint8{170, 216, 255}}, // pale blue
	{0.40, [3]uint8{64, 140, 255}},  // bright blue
	{0.60, [3]uint8{20, 70, 220}},   // blue
	{0.80, [3]uint8{8, 25, 120}},    // deep blue
	{1.00, [3]uint8{0, 0, 0}},       // black
})

// greenPalette goes white -> light green -> green -> deep green -> black.
var greenPalette = buildGradient([]gradientStop{
	{0.00, [3]uint8{255, 255, 255}}, // white hot
	{0.20, [3]uint8{190, 255, 180}}, // pale green
	{0.40, [3]uint8{90, 240, 100}},  // bright green
	{0.60, [3]uint8{30, 200, 70}},   // green
	{0.80, [3]uint8{10, 100, 30}},   // deep green
	{1.00, [3]uint8{0, 0, 0}},       // black
})

// smokePalette goes white -> yellow -> orange -> red -> grey -> black,
// mimicking a smoldering fire dying into ash.
var smokePalette = buildGradient([]gradientStop{
	{0.00, [3]uint8{255, 245, 180}}, // warm white tip (little pure white)
	{0.10, [3]uint8{255, 228, 90}},  // yellow rises fast
	{0.25, [3]uint8{255, 210, 60}},  // golden yellow (wider band)
	{0.45, [3]uint8{255, 140, 30}},  // orange
	{0.68, [3]uint8{210, 50, 20}},   // red
	{0.95, [3]uint8{120, 120, 120}}, // grey (ash) — very narrow band
	{1.00, [3]uint8{0, 0, 0}},       // black
})

type gradientStop struct {
	t float64 // position in [0, 1], 0 = hottest
	c [3]uint8
}

// buildGradient interpolates stops linearly into paletteSize entries,
// entry 0 = t=0 (hottest), entry 36 = t=1 (coldest), matching the layout of
// the DOOM palette (index 36 = white, index 0 = black).
func buildGradient(stops []gradientStop) [paletteSize][3]uint8 {
	var out [paletteSize][3]uint8
	for i := 0; i < paletteSize; i++ {
		t := 1 - float64(i)/fireMaxColor // index 0 -> t=1 (black), 36 -> t=0 (white)
		// Find the surrounding stops.
		lo, hi := stops[0], stops[len(stops)-1]
		for s := 0; s+1 < len(stops); s++ {
			if t >= stops[s].t && t <= stops[s+1].t {
				lo, hi = stops[s], stops[s+1]
				break
			}
		}
		span := hi.t - lo.t
		f := 0.0
		if span > 0 {
			f = (t - lo.t) / span
		}
		for c := 0; c < 3; c++ {
			v := float64(lo.c[c]) + f*(float64(hi.c[c])-float64(lo.c[c]))
			out[i][c] = uint8(v + 0.5)
		}
	}
	return out
}

// palettes is indexed by the palette selector (0 = fire, 1 = blue, 2 = green,
// 3 = smoke).
var palettes = [4][paletteSize][3]uint8{firePalette, bluePalette, greenPalette, smokePalette}

var paletteNames = [4]string{"fire", "blue", "green", "smoke"}

type fireSim struct {
	w, h   int
	pixels []uint8
	// wind shifts the flame drift right (positive) or left (negative), in
	// milli-units: 100 = one pixel of drift per row. Key presses nudge it
	// by 25 (0.25) so the wind reacts slowly.
	windv atomic.Int64
	// level is the fire intensity, 0 (dying embers) to 10 (article default).
	level atomic.Int64
	// lit is false once Home has cut the fuel line.
	lit atomic.Bool
	// pal selects the color palette: 0 = fire, 1 = blue, 2 = green, 3 = smoke.
	pal atomic.Int64
}

func newFire(w, h int) *fireSim {
	f := &fireSim{w: w, h: h, pixels: make([]uint8, w*h)}
	f.level.Store(10) // article default: fully intense
	f.lit.Store(true)
	f.ignite()
	return f
}

// ignite seeds the bottom row with the white heat source.
func (f *fireSim) ignite() {
	for x := 0; x < f.w; x++ {
		f.pixels[(f.h-1)*f.w+x] = fireMaxColor
	}
}

// extinguish cuts the fuel: the source row fades out over the next frames
// (instead of vanishing in one, which makes the fire visibly detach and
// slide upward) and the remaining heat burns itself out upward.
func (f *fireSim) extinguish() {
	f.lit.Store(false)
}

// maxPixelRow returns the hottest pixel in one row.
func (f *fireSim) maxPixelRow(y int) uint8 {
	var m uint8
	for _, p := range f.pixels[y*f.w : (y+1)*f.w] {
		if p > m {
			m = p
		}
	}
	return m
}

// maxPixel returns the hottest pixel in the framebuffer.
func (f *fireSim) maxPixel() uint8 {
	var m uint8
	for _, p := range f.pixels {
		if p > m {
			m = p
		}
	}
	return m
}

func (f *fireSim) doFire() {
	wind := int(f.windv.Load() / 100)     // milli-units -> pixels of drift per row
	maxD := 1 + (9-int(f.level.Load()))/3 // level 10..7 -> 1 (article), lower -> faster cooling
	if maxD < 1 {
		maxD = 1
	}
	if !f.lit.Load() {
		// Fuel line cut: fade the source row out one step per frame so the
		// bottom of the fire dies in place instead of lifting off.
		row := f.pixels[(f.h-1)*f.w : f.h*f.w]
		for x, p := range row {
			if p > 0 {
				d := uint8(maxD)
				if d > p {
					d = p
				}
				row[x] = p - d
			}
		}
	}
	for x := 0; x < f.w; x++ {
		for y := 1; y < f.h; y++ { // bottom row is the fuel line
			f.spreadFire(y*f.w+x, wind, maxD)
		}
	}
}

// spreadFire propagates heat from src to the pixel above it. wind biases the
// sideways drift, maxD (derived from the intensity level) is the maximum
// random decay per step: maxD=1 gives the article's exact `- (rand & 1)`,
// larger values cool faster. Direct translation of the article's final
// spreadFire() with wind added (the article leaves wind as an exercise).
func (f *fireSim) spreadFire(src, wind, maxD int) {
	pixel := f.pixels[src]
	if pixel == 0 {
		f.pixels[src-f.w] = 0
		return
	}
	r := rand.Intn(3) & 3 // 0..3, matching Math.round(Math.random()*3.0)&3
	// The target lives in the row above src, in the source column shifted by
	// the random drift plus wind, clamped so it stays inside that row.
	above := src - f.w
	col := above%f.w - r + 1 + wind
	if col < 0 { // wind pinned against the left edge
		col = 0
	}
	if col >= f.w { // wind pinned against the right edge
		col = f.w - 1
	}
	decay := r % (maxD + 1)
	if decay >= int(pixel) {
		decay = int(pixel) // no underflow: cold pixels stop at 0
	}
	dst := above - above%f.w + col
	f.pixels[dst] = pixel - uint8(decay)
}

// encodeSixel writes the framebuffer as one Sixel image. The framebuffer is
// split into bands of 6 rows; for each band, each used palette color gets a
// color-select (#n) followed by one character per column whose 6 bits are the
// on/off pixels for the 6 rows (bit 0 = top row), offset by 0x3f.
func (f *fireSim) encodeSixel(buf *bytes.Buffer, px []uint8) {
	w, h := f.w, f.h
	pal := palettes[f.pal.Load()]

	buf.WriteString("\x1bP0;1q") // DCS, aspect 2:1, transparent background
	// Raster attributes: pixel aspect 1:1, full size.
	fmt.Fprintf(buf, "\"1;1;%d;%d", w, h)

	// Palette: RGB scaled to the 0-100 range Sixel expects.
	for i, c := range pal {
		fmt.Fprintf(buf, "#%d;2;%d;%d;%d", i,
			int(c[0])*100/255, int(c[1])*100/255, int(c[2])*100/255)
	}

	band := make([]byte, w)
	counts := make([]int, paletteSize)
	bands := (h + 5) / 6
	for b := 0; b < bands; b++ {
		top := b * 6
		rows := h - top
		if rows > 6 {
			rows = 6
		}
		// Which colors appear in this band?
		for i := range counts {
			counts[i] = 0
		}
		for y := top; y < top+rows; y++ {
			row := px[y*w : y*w+w]
			for x := 0; x < w; x++ {
				counts[row[x]]++
			}
		}
		for c := 0; c < paletteSize; c++ {
			if counts[c] == 0 {
				continue
			}
			buf.WriteByte('#')
			buf.WriteString(strconv.Itoa(c))
			for x := 0; x < w; x++ {
				var bits byte
				for y := 0; y < rows; y++ {
					if px[(top+y)*w+x] == uint8(c) {
						bits |= 1 << y // bit 0 = top row of the sixel char
					}
				}
				band[x] = 0x3f + bits
			}
			buf.Write(band)
		}
		buf.WriteByte('-') // newline between bands
	}
	buf.WriteString("\x1b\\") // ST, end of Sixel
}

// encodeKitty writes the framebuffer as one Kitty graphics protocol image.
// The frame is transmitted as direct RGBA bytes (f=32), base64-encoded and
// chunked at 4096 bytes. Every frame gets a fresh image id; the previous
// image is deleted after the new one is placed (pre-1.4 Ghostty does not
// replace data when an existing id is retransmitted). Placement is at the
// current cursor position (a=T). cw/ch (when > 0) are placement cell counts
// (kitty c/r): the terminal scales the image to fit that many cells — that is
// how -scale zooms without touching the image dimensions. q is the quiet
// level: 1 reports only errors, 2 suppresses all responses.
func (f *fireSim) encodeKitty(buf *bytes.Buffer, px []uint8, cw, ch, id, prev, q int) {
	w, h := f.w, f.h
	pal := palettes[f.pal.Load()]
	raw := make([]byte, w*h*4)
	i := 0
	for _, p := range px {
		if p == 0 {
			// Background: fully transparent so the terminal bg shows through.
			i += 4
			continue
		}
		c := pal[p]
		raw[i], raw[i+1], raw[i+2], raw[i+3] = c[0], c[1], c[2], 0xff
		i += 4
	}
	b64 := base64.StdEncoding.EncodeToString(raw)

	geo := fmt.Sprintf("s=%d,v=%d", w, h)
	if cw > 0 && ch > 0 {
		geo += fmt.Sprintf(",c=%d,r=%d", cw, ch)
	}

	const chunk = 4096
	if len(b64) <= chunk {
		// Fits in a single APC: no m key at all.
		fmt.Fprintf(buf, "\x1b_Ga=T,f=32,i=%d,q=%d,%s;%s\x1b\\", id, q, geo, b64)
	} else {
		fmt.Fprintf(buf, "\x1b_Ga=T,f=32,i=%d,q=%d,%s,m=1;", id, q, geo)
		for len(b64) > chunk {
			buf.WriteString(b64[:chunk])
			b64 = b64[chunk:]
			buf.WriteString("\x1b\\\x1b_Gm=1;") // continue in a new chunk
		}
		// Last chunk: explicit m=0. An empty-key continuation is rejected
		// by Ghostty 1.4 ("invalid data") even though m defaults to 0.
		buf.WriteString("\x1b\\\x1b_Gm=0;")
		buf.WriteString(b64)
		buf.WriteString("\x1b\\")
	}
	if prev > 0 {
		// Free the previous image now that the new one is on screen.
		fmt.Fprintf(buf, "\x1b_Ga=d,d=i,i=%d,q=%d\x1b\\", prev, q)
	}
}

// --- terminal plumbing (Linux, no external deps) ---

const (
	tiocgwinsz = 0x5413
	tiocgets   = 0x5401
	tiocsets   = 0x5402
)

type winsize struct {
	row, col, xpixel, ypixel uint16
}

type termios struct {
	Iflag, Oflag, Cflag, Lflag uint32
	Line                       uint8
	Cc                         [32]uint8
	Ispeed, Ospeed             uint32
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

func terminalSize() (cols, rows, cellW, cellH int, err error) {
	var ws winsize
	if err = ioctl(os.Stdout.Fd(), tiocgwinsz, unsafe.Pointer(&ws)); err != nil {
		return 0, 0, 0, 0, err
	}
	cols, rows = int(ws.col), int(ws.row)
	if ws.xpixel > 0 && ws.ypixel > 0 && cols > 0 && rows > 0 {
		cellW, cellH = int(ws.xpixel)/cols, int(ws.ypixel)/rows
	}
	return cols, rows, cellW, cellH, nil
}

// enterRaw switches the terminal on fd into raw mode with the given VMIN/VTIME
// (in 0.1 s units) read semantics and returns the previous settings.
func enterRaw(fd uintptr, vmin, vtime byte) (*termios, error) {
	old, err := tcGet(fd)
	if err != nil {
		return nil, err
	}
	raw := *old
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = vmin
	raw.Cc[syscall.VTIME] = vtime
	if err := tcSet(fd, &raw); err != nil {
		tcSet(fd, old)
		return nil, err
	}
	return old, nil
}

// savedTermios holds the terminal settings to restore on exit while the
// interactive key reader keeps stdin in raw mode.
var savedTermios *termios

func restoreTermios() {
	if savedTermios != nil {
		tcSet(os.Stdin.Fd(), savedTermios)
		savedTermios = nil
	}
}

// probeProtocol detects graphics support. It sends a Kitty graphics query
// (checking for the "OK" acknowledgement) and a primary device attributes
// request (checking for DA1 feature 4 = sixel) in one raw-mode session.
// A terminal may support both, so both flags are reported independently.
func probeProtocol() (kitty, sixel bool) {
	fd := os.Stdin.Fd()
	old, err := enterRaw(fd, 0, 5) // 0.5 s read timeout
	if err != nil {
		return false, false
	}
	defer tcSet(fd, old)

	// Kitty graphics support query: 1x1 RGB pixel, action=query.
	// Followed by DA1 to detect sixel.
	os.Stdout.WriteString("\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c")
	buf := make([]byte, 256)
	n, _ := os.Stdin.Read(buf)
	resp := string(buf[:n])

	return parseProbeResponse(resp)
}

// parseProbeResponse parses terminal replies to the kitty graphics query and
// DA1 request. Kitty acks with "\x1b_Gi=31;OK\x1b\\" (or an error). DA1
// responses look like "\x1b[?62;4;6;9;15;22c" — feature 4 = sixel.
func parseProbeResponse(resp string) (kitty, sixel bool) {
	if i := strings.Index(resp, "\x1b_G"); i >= 0 {
		if j := strings.Index(resp[i:], ";OK"); j > 0 {
			kitty = true
		}
	}
	for _, field := range strings.Split(strings.TrimPrefix(resp, "\x1b[?"), ";") {
		if strings.TrimRight(field, "c\r\n") == "4" {
			sixel = true
			break
		}
	}
	return kitty, sixel
}

// printProtocolCheck probes the terminal and reports supported graphics
// protocols. Returns the chosen protocol name ("kitty" or "sixel"), or "" if
// none is supported.
func printProtocolCheck() string {
	kitty, sixel := probeProtocol()
	fmt.Printf("terminal graphics support:\n")
	fmt.Printf("  kitty graphics protocol: %s\n", yesNo(kitty))
	fmt.Printf("  sixel:                   %s\n", yesNo(sixel))
	switch {
	case kitty:
		fmt.Println("would use: kitty")
		return "kitty"
	case sixel:
		fmt.Println("would use: sixel")
		return "sixel"
	default:
		fmt.Println("would use: none (no supported protocol detected)")
		return ""
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func tcGet(fd uintptr) (*termios, error) {
	var t termios
	if err := ioctl(fd, tiocgets, unsafe.Pointer(&t)); err != nil {
		return nil, err
	}
	return &t, nil
}

func tcSet(fd uintptr, t *termios) error {
	return ioctl(fd, tiocsets, unsafe.Pointer(t))
}

func pickFireSize(scale int) (w, h int) {
	if scale < 1 {
		scale = 1
	}
	cols, rows, cellW, cellH, err := terminalSize()
	if err != nil || cols <= 0 || rows <= 0 {
		// Not a tty: modest default, still honoring the scale.
		w, h = 900/scale, 360/scale
	} else {
		if cellW <= 0 || cellH <= 0 {
			// Terminal reports cell counts but not pixel sizes: assume a
			// common 10x20 px cell.
			cellW, cellH = 10, 20
		}
		// One fire pixel = `scale` screen pixels, filling the window: the
		// fire's resolution therefore decreases as the scale grows.
		w = cols * cellW / scale
		h = rows * cellH / scale
	}
	if w > fireWidthMax {
		w = fireWidthMax
	}
	if h > fireHeightMax {
		h = fireHeightMax
	}
	if w < 80 {
		w = 80
	}
	if h < 60 {
		h = 60
	}
	return w, h
}

// upscale stretches src (sw x sh) by an integer factor with nearest-neighbor
// sampling, reusing dst. Used only by the sixel path: sixel has no draw-time
// scaling, so each fire pixel must be emitted as a zoom×zoom pixel block.
func upscale(dst, src []uint8, sw, sh, f int) []uint8 {
	if f <= 1 {
		return src
	}
	dw := sw * f
	need := dw * sh * f
	if len(dst) < need {
		dst = make([]uint8, need)
	}
	for y := 0; y < sh; y++ {
		srcRow := src[y*sw : (y+1)*sw]
		dstRow := dst[y*f*dw : (y*f+1)*dw]
		for x := 0; x < sw; x++ {
			v := srcRow[x]
			for dx := 0; dx < f; dx++ {
				dstRow[x*f+dx] = v
			}
		}
		for k := 1; k < f; k++ { // replicate the row down
			copy(dst[(y*f+k)*dw:(y*f+k+1)*dw], dstRow)
		}
	}
	return dst[:need]
}

func main() {
	var (
		width    = flag.Int("width", 0, "screen width of the fire area in pixels (0 = auto)")
		height   = flag.Int("height", 0, "screen height of the fire area in pixels (0 = auto)")
		scale    = flag.Int("scale", 1, "screen pixels per fire pixel: fire auto-resolution shrinks as scale grows so the fire keeps filling the window (sixel zoom is block-replicated, kitty scales via cells)")
		fps      = flag.Int("fps", 30, "frames per second")
		protocol = flag.String("protocol", "auto", "graphics protocol: auto, sixel, kitty")
		check    = flag.Bool("check", false, "report supported graphics protocols and exit")
		showErr  = flag.Bool("show-errors", false, "kitty: let the terminal report graphics errors (q=1) and print them on exit")
		test     = flag.Bool("test", false, "kitty: display a 2x2 red test image and exit (bypasses the fire renderer)")
	)
	flag.Parse()

	if *check {
		if p := printProtocolCheck(); p == "" {
			os.Exit(1) // exit code 1: no supported protocol
		}
		return
	}

	if *test {
		runKittyTestImage()
		return
	}

	switch *protocol {
	case "auto":
		kitty, sixel := probeProtocol()
		switch {
		case kitty:
			*protocol = "kitty"
		case sixel:
			*protocol = "sixel"
		default:
			fmt.Fprintln(os.Stderr, "warning: terminal reported neither kitty graphics nor sixel support; trying sixel anyway. Use -protocol to override.")
			*protocol = "sixel"
		}
		fmt.Fprintf(os.Stderr, "using %s graphics protocol\n", *protocol)
	case "sixel", "kitty":
		// explicit choice
	default:
		fmt.Fprintf(os.Stderr, "unknown -protocol %q (want auto, sixel or kitty)\n", *protocol)
		os.Exit(2)
	}

	// -width/-height are SCREEN dimensions of the fire area (0 = auto-fill
	// the terminal). Fire resolution = screen size / scale: one fire pixel
	// occupies `zoom` screen pixels. pickFireSize returns the auto FIRE
	// resolution (terminal / scale), so its screen size is fire * zoom.
	zoom := *scale
	if zoom < 1 {
		zoom = 1
	}
	aw, ah := pickFireSize(*scale)
	sw, sh := *width, *height
	if sw <= 0 {
		sw = aw * zoom
	}
	if sh <= 0 {
		sh = ah * zoom
	}
	w, h := sw/zoom, sh/zoom // fire resolution in fire pixels
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	// Display: the fire occupies sw×sh screen pixels.
	//   kitty: transmit the image at the fire's own w×h and let the terminal
	//     scale it into cells spanning sw×sh screen pixels.
	//   sixel: no draw-time scaling exists, so the encoder replicates each
	//     fire pixel into a zoom×zoom block (see upscale).
	_, _, cellW, cellH, _ := terminalSize()
	if cellW <= 0 || cellH <= 0 {
		cellW, cellH = 10, 20 // assumption used only for kitty c/r placement
	}
	cellCols := (sw + cellW - 1) / cellW
	cellRows := (sh + cellH - 1) / cellH

	out := bufio.NewWriterSize(os.Stdout, 1<<20)
	sim := newFire(w, h)
	frame := new(bytes.Buffer)

	// Enter alternate screen, hide cursor. Restore on Ctrl-C.
	fmt.Fprint(os.Stdout, "\x1b[?1049h\x1b[?25l")
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		shutdown(*protocol, *showErr)
		os.Exit(0)
	}()

	q := 2 // kitty quiet level: suppress all responses
	if *showErr {
		q = 1 // report errors (OK acks stay suppressed)
	}

	// Raw mode so arrow keys arrive immediately (cooked mode line-buffers).
	// ISIG stays off in raw mode, so Ctrl-C arrives as byte 0x03 and the key
	// reader handles quitting.
	if t, err := enterRaw(os.Stdin.Fd(), 1, 0); err == nil {
		savedTermios = t
	}
	fmt.Fprintln(os.Stderr, "controls: ← → wind   ↑ ↓ heat (relights)   Home max fire / End burn out   b/g/s/r palette   q / Ctrl-C quit")

	// Key reader: translates escape sequences into wind/heat changes.
	go func() {
		const (
			windMax    = 800 // milli-units: ±8 pixels of drift per row
			windStep   = 25  // 0.25 per press: wind reacts slowly
			levelMax   = 10
			heatRepeat = 100 * time.Millisecond // ↑/↓ repeat rate while held
			windRepeat = 250 * time.Millisecond // ←/→ repeat rate while held (slower: wind is touchy)
		)
		var lastWind, lastHeat time.Time
		b := make([]byte, 32)
		for {
			n, err := os.Stdin.Read(b)
			if err != nil {
				return
			}
			for i := 0; i < n; i++ {
				switch c := b[i]; {
				case c == 'b' || c == 'B': // blue palette
					sim.pal.Store(1)
				case c == 'g' || c == 'G': // green palette
					sim.pal.Store(2)
				case c == 's' || c == 'S': // smoke palette (white->yellow->orange->red->grey->black)
					sim.pal.Store(3)
				case c == 'r' || c == 'R': // original fire palette
					sim.pal.Store(0)
				case c == 3 || c == 'q' || c == 'Q': // Ctrl-C, q
					shutdown(*protocol, *showErr)
					os.Exit(0)
				case c == 0x1b && i+2 < n && (b[i+1] == '[' || b[i+1] == 'O'):
					now := time.Now()
					relightMax := func() { // Home semantics: relight + max heat
						if now.Sub(lastHeat) >= heatRepeat {
							lastHeat = now
							if !sim.lit.Load() {
								sim.ignite()
								sim.lit.Store(true)
							}
							sim.level.Store(levelMax)
						}
					}
					switch b[i+2] {
					case 'C': // right: wind right, gently
						if now.Sub(lastWind) >= windRepeat {
							lastWind = now
							if w := sim.windv.Load(); w < windMax {
								sim.windv.Store(w + windStep)
							}
						}
					case 'D': // left: wind left, gently
						if now.Sub(lastWind) >= windRepeat {
							lastWind = now
							if w := sim.windv.Load(); w > -windMax {
								sim.windv.Store(w - windStep)
							}
						}
					case 'A': // up: more heat (relights the fire if extinguished)
						if now.Sub(lastHeat) >= heatRepeat {
							lastHeat = now
							if !sim.lit.Load() {
								sim.ignite()
								sim.lit.Store(true)
							}
							if l := sim.level.Load(); l < levelMax {
								sim.level.Store(l + 1)
							}
						}
					case 'B': // down: less heat
						if now.Sub(lastHeat) >= heatRepeat {
							lastHeat = now
							if l := sim.level.Load(); l > 0 {
								sim.level.Store(l - 1)
							}
						}
					case 'H': // Home: max fire (relights if burnt out)
						relightMax()
					case 'F': // End: cut the fuel, let the fire burn out
						sim.extinguish()
					case '1', '7': // Home (CSI 1~/7~)
						if i+3 < n && b[i+3] == '~' {
							relightMax()
							i++
						}
					case '4', '8': // End (CSI 4~/8~)
						if i+3 < n && b[i+3] == '~' {
							sim.extinguish()
							i++
						}
					}
					i += 2 // consume the whole sequence
				}
			}
		}
	}()

	frameID := 0
	var scaled []uint8 // sixel-only: zoomed frame buffer (reused)
	delay := time.Second / time.Duration(*fps)
	for {
		sim.doFire()
		px := sim.pixels
		if *protocol != "kitty" && zoom > 1 {
			scaled = upscale(scaled, px, w, h, zoom)
			px = scaled
		}
		// Kitty placement cells: only needed when zooming; at zoom 1 the
		// image draws natively 1:1.
		kc, kr := 0, 0
		if zoom > 1 {
			kc, kr = cellCols, cellRows
		}

		frame.Reset()
		frame.WriteByte('\r')          // guard against wrap artifacts
		frame.WriteString("\x1b[1;1H") // home cursor: redraw in place
		prev := frameID
		frameID++
		if *protocol == "kitty" {
			sim.encodeKitty(frame, px, kc, kr, frameID, prev, q)
		} else {
			sim.encodeSixel(frame, px)
		}
		// Status line on top of the (transparent) cold top rows.
		fmt.Fprintf(frame, "\x1b[1;1H\x1b[90m wind %+.1f  heat %d/10  %s \x1b[0m",
			float64(sim.windv.Load())/100, sim.level.Load(),
			paletteNames[sim.pal.Load()])

		out.Write(frame.Bytes())
		if out.Flush() != nil {
			return // stdout gone; exit quietly
		}
		time.Sleep(delay)
	}
}

// runKittyTestImage sends a single 2x2 red RGBA image via the kitty graphics
// protocol (transmit + display at the cursor), then waits for the terminal's
// response. q=0 so BOTH success (OK) and errors are reported — q=1 would
// suppress the OK ack and make success indistinguishable from silence.
// If the red square does not appear, graphics are disabled in the terminal or
// an intermediate layer (tmux, ssh) is eating the escape sequences.
func runKittyTestImage() {
	const (
		w, h = 2, 2
		id   = 99
	)
	// Solid red, opaque, row-major RGBA.
	raw := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		raw[i*4], raw[i*4+1], raw[i*4+2], raw[i*4+3] = 255, 0, 0, 255
	}
	payload := base64.StdEncoding.EncodeToString(raw)
	fmt.Fprintf(os.Stdout, "\x1b_Ga=T,f=32,s=%d,v=%d,i=%d,q=0;%s\x1b\\", w, h, id, payload)

	// Kitty acks success with ESC_Gi=99;OK (suppressed by q=1) and failures
	// with ESC_Gi=99;E... — drain for whatever comes back.
	fd := os.Stdin.Fd()
	old, err := enterRaw(fd, 0, 5) // 0.5 s read timeout
	if err == nil {
		buf := make([]byte, 512)
		n, _ := os.Stdin.Read(buf)
		tcSet(fd, old)
		resp := string(buf[:n])
		switch {
		case strings.Contains(resp, ";OK"):
			fmt.Println("kitty test image: terminal acknowledged success")
		case strings.Contains(resp, ";E"):
			i := strings.Index(resp, ";")
			fmt.Fprintf(os.Stderr, "kitty test image failed: %s\n",
				strings.TrimSuffix(resp[i+1:], "\x1b\\"))
			os.Exit(1)
		default:
			fmt.Fprintln(os.Stderr, "kitty test image: no response — protocol likely unsupported or blocked (tmux? image-storage-limit=0?)")
			os.Exit(1)
		}
	}
	fmt.Println("if no red square appeared above, kitty graphics are not reaching the terminal")
}

// shutdown restores the terminal, reports any queued graphics error responses
// when -show-errors is on, and for kitty deletes every transmitted image so
// nothing lingers in the scrollback or image storage.
func shutdown(protocol string, reportErrors bool) {
	restoreTermios()
	if reportErrors && protocol == "kitty" {
		for _, msg := range drainGraphicsErrors() {
			fmt.Fprintf(os.Stderr, "kitty graphics error: %s\n", msg)
		}
	}
	var b strings.Builder
	if protocol == "kitty" {
		b.WriteString("\x1b_Ga=d,d=A,q=2\x1b\\")
	}
	b.WriteString("\x1b[?25h\x1b[?1049l") // show cursor, leave alt screen
	os.Stdout.WriteString(b.String())
}

// drainGraphicsErrors reads pending kitty graphics error responses from stdin
// (they only arrive when q=1). Each response looks like
// "\x1b_Gi=3;EINVAL:message\x1b\\"; the payload between ';' and ST is returned.
func drainGraphicsErrors() []string {
	fd := os.Stdin.Fd()
	old, err := enterRaw(fd, 0, 2) // 0.2 s read timeout
	if err != nil {
		return nil
	}
	defer tcSet(fd, old)

	var msgs []string
	buf := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(buf)
		if n == 0 || err != nil {
			break
		}
		for _, resp := range bytes.Split(buf[:n], []byte("\x1b\\")) {
			resp = bytes.TrimPrefix(resp, []byte("\x1b_G"))
			if i := bytes.IndexByte(resp, ';'); i >= 0 {
				msgs = append(msgs, string(resp[i+1:]))
			}
		}
	}
	return msgs
}
