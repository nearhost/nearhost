package proxy

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"strconv"
	"sync"

	"github.com/nearhost/nearhost/internal/report"
)

// The shell is what lets a browser install the page as an app: a manifest
// and the icons. All of it is the same for every visitor, so it is served
// without the gate and never varies with cookies. The page's own service
// worker and its offline page are retired: the web app has its worker, at
// /service-worker.js, and /sw.js is retiredWorkerJS for the browsers that
// still have the old one.

// retiredWorkerJS stands in at /sw.js for the page's old worker, which a
// browser keeps and checks for updates until something replaces it. It
// takes over at once, deletes the old worker's caches and has no fetch
// handler, so every request goes to the network as if there were no
// worker. It never unregisters: the registration at / is the web app's
// too, which replaces this one when the app registers its own.
const retiredWorkerJS = `// Nearhost's page no longer has a service worker: this one retires the old one.
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => {
  e.waitUntil(caches.keys().then(keys => Promise.all(
    keys.filter(k => k.startsWith('nearhost-shell-')).map(k => caches.delete(k)))));
});
`

// shellAsset is one file of the shell.
type shellAsset struct {
	contentType string
	body        func(h *Home) []byte
}

// shellAssets maps each shell path to its file.
var shellAssets = map[string]shellAsset{
	"/manifest.webmanifest": {"application/manifest+json", func(h *Home) []byte { return h.manifest }},
	"/sw.js":                {"text/javascript; charset=utf-8", func(*Home) []byte { return []byte(retiredWorkerJS) }},
	"/icon-180.png":         {"image/png", func(*Home) []byte { return markPNG(180) }},
	"/icon-192.png":         {"image/png", func(*Home) []byte { return markPNG(192) }},
	"/icon-512.png":         {"image/png", func(*Home) []byte { return markPNG(512) }},
}

// renderShell renders the file of the shell that depends on the machine's
// name, the manifest.
func (h *Home) renderShell() error {
	name := "Nearhost"
	if h.Machine != "" {
		name = "Nearhost on " + h.Machine
	}
	type icon struct {
		Src   string `json:"src"`
		Sizes string `json:"sizes"`
		Type  string `json:"type"`
	}
	manifest, err := json.MarshalIndent(map[string]any{
		"name":             name,
		"short_name":       "Nearhost",
		"display":          "standalone",
		"start_url":        "/",
		"scope":            "/",
		"background_color": "#111013",
		"theme_color":      "#111013",
		"icons": []icon{
			{"/icon-192.png", "192x192", "image/png"},
			{"/icon-512.png", "512x512", "image/png"},
		},
	}, "", "  ")
	if err != nil {
		return err
	}
	h.manifest = manifest
	return nil
}

// serveShell answers a request for one of the shell's paths at a page host,
// GET and HEAD only, and reports whether it answered. No cookie is needed,
// given or varied on: the files are the same for everyone. While a web app
// is set, its own file at the path wins (see serveApp): its manifest and
// icons replace these.
func (h *Home) serveShell(w http.ResponseWriter, r *http.Request) bool {
	asset, ok := shellAssets[r.URL.Path]
	if !ok || !h.atShellHost(r) {
		return false
	}
	if a := currentApp(); a != nil {
		if _, ok := a.file(r.URL.Path); ok {
			return false
		}
	}
	hdr := w.Header()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hdr.Set("Allow", "GET, HEAD")
		refuse(w, r, report.ProxyMethodNotAllowed, http.StatusMethodNotAllowed)
		return true
	}
	body := asset.body(h)
	hdr.Set("Content-Type", asset.contentType)
	hdr.Set("Content-Length", strconv.Itoa(len(body)))
	// The worker and the manifest must update with the core.
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
	return true
}

// atShellHost reports whether r is at one of the page's hosts, where the
// shell and the web app are served: nearhost.localhost from loopback,
// localhost, or the network host.
func (h *Home) atShellHost(r *http.Request) bool {
	return atPageHost(r) || requestHost(r) == homeHost || h.atNetworkHost(r)
}

// markPNGs holds the mark at each size, drawn once.
var markPNGs = map[int]func() []byte{
	180: sync.OnceValue(func() []byte { return drawMark(180) }),
	192: sync.OnceValue(func() []byte { return drawMark(192) }),
	512: sync.OnceValue(func() []byte { return drawMark(512) }),
}

// markPNG is Nearhost's mark as a PNG of size by size pixels, for 180, 192
// and 512. Any other size is drawn each time.
func markPNG(size int) []byte {
	if f, ok := markPNGs[size]; ok {
		return f()
	}
	return drawMark(size)
}

var (
	markGround  = color.NRGBA{0x19, 0x17, 0x1C, 0xFF}
	markChevron = color.NRGBA{0xFF, 0x70, 0xC8, 0xFF}
	markDot     = color.NRGBA{0xF4, 0xEE, 0xF2, 0xFF}
)

// supersample is how many samples per side make one pixel.
const supersample = 4

// markTransform is the scale and offset taking mark units to pixels.
func markTransform(size int) (k, ox, oy float64) {
	k = float64(size) * 0.56 / 44.5
	return k, float64(size)/2 - 31.25*k, float64(size)/2 - 32*k
}

// drawMark draws the mark on the 64-unit grid, scaled so its 44.5-unit width
// is 56% of size and centred on the mark point (31.25, 32), as the website's
// brand squares are: the ground over the whole square, the prompt chevron M13 17l15 15-15 15 stroked 8
// wide with round caps and joins, and the dot at (46,44), radius 7.5. Each
// pixel averages 4x4 samples.
func drawMark(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	k, ox, oy := markTransform(size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var r, g, b float64
			for sy := 0; sy < supersample; sy++ {
				for sx := 0; sx < supersample; sx++ {
					px := ((float64(x) + (float64(sx)+0.5)/supersample) - ox) / k
					py := ((float64(y) + (float64(sy)+0.5)/supersample) - oy) / k
					c := markGround
					switch {
					case math.Hypot(px-46, py-44) <= 7.5:
						c = markDot
					case chevronDistance(px, py) <= 4:
						c = markChevron
					}
					r += float64(c.R)
					g += float64(c.G)
					b += float64(c.B)
				}
			}
			n := float64(supersample * supersample)
			img.SetNRGBA(x, y, color.NRGBA{uint8(math.Round(r / n)), uint8(math.Round(g / n)), uint8(math.Round(b / n)), 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err) // encoding to memory cannot fail
	}
	return buf.Bytes()
}

// chevronDistance is the distance from (x, y) to the chevron's centre line:
// two segments, (13,17) to (28,32) and (28,32) to (13,47). Within half the
// stroke width of it is inside the round-capped, round-joined stroke.
func chevronDistance(x, y float64) float64 {
	return math.Min(segmentDistance(x, y, 13, 17, 28, 32), segmentDistance(x, y, 28, 32, 13, 47))
}

// segmentDistance is the distance from (x, y) to the segment (ax,ay)-(bx,by).
func segmentDistance(x, y, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	t := math.Max(0, math.Min(1, ((x-ax)*dx+(y-ay)*dy)/(dx*dx+dy*dy)))
	return math.Hypot(x-(ax+t*dx), y-(ay+t*dy))
}
