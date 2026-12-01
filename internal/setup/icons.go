package setup

import (
	"bytes"
	"embed"
	"encoding/binary"
	"fmt"
)

// The Syre icon (web/public/logo.svg on a square transparent canvas), rendered once to
// PNG at the sizes the desktops ask for. setup writes them as hicolor theme icons on
// Linux and wraps them in an .ico on Windows. macOS gets its own squircle-backed PNGs
// (syre-mac-*.png: an 824x824 continuous-corner squircle on a 1024x1024 canvas with the
// shield filling it to minor padding) so macOS does not shrink the bare transparent
// shield inside a fallback rounded-square plate.
//
//go:embed assets/*.png assets/syre.svg
var assets embed.FS

// iconSizes are the PNG sizes in assets/.
var iconSizes = []int{16, 24, 32, 48, 64, 128, 256, 512}

// iconPNG returns the embedded PNG of size px.
func iconPNG(px int) []byte {
	b, err := assets.ReadFile(fmt.Sprintf("assets/syre-%d.png", px))
	if err != nil {
		panic(err) // embedded at build time
	}
	return b
}

// macIconPNG returns the embedded macOS squircle PNG of size px.
func macIconPNG(px int) []byte {
	b, err := assets.ReadFile(fmt.Sprintf("assets/syre-mac-%d.png", px))
	if err != nil {
		panic(err) // embedded at build time
	}
	return b
}

// iconSVG returns the scalable icon.
func iconSVG() []byte {
	b, err := assets.ReadFile("assets/syre.svg")
	if err != nil {
		panic(err)
	}
	return b
}

// icnsTypes maps the .icns PNG element types to their pixel size (the @2x types hold
// the doubled size).
var icnsTypes = []struct {
	typ string
	px  int
}{
	{"icp4", 16}, {"ic11", 32}, // 16, 16@2x
	{"icp5", 32}, {"ic12", 64}, // 32, 32@2x
	{"ic07", 128}, {"ic13", 256}, // 128, 128@2x
	{"ic08", 256}, {"ic14", 512}, // 256, 256@2x
	{"ic09", 512}, {"ic10", 1024}, // 512, 512@2x
}

// ICNS builds a macOS .icns file from the embedded macOS squircle PNGs (every element
// PNG-encoded, which macOS 10.7 and later read).
func ICNS() []byte {
	var body bytes.Buffer
	for _, t := range icnsTypes {
		png := macIconPNG(t.px)
		body.WriteString(t.typ)
		_ = binary.Write(&body, binary.BigEndian, uint32(8+len(png)))
		body.Write(png)
	}
	var out bytes.Buffer
	out.WriteString("icns")
	_ = binary.Write(&out, binary.BigEndian, uint32(8+body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

// icoSizes are the sizes put in the Windows .ico.
var icoSizes = []int{16, 24, 32, 48, 64, 128, 256}

// ICO builds a Windows .ico file with PNG-compressed images (Windows Vista and later).
func ICO() []byte {
	var out bytes.Buffer
	n := len(icoSizes)
	_ = binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(n)})
	offset := 6 + 16*n
	var images [][]byte
	for _, px := range icoSizes {
		png := iconPNG(px)
		images = append(images, png)
		dim := byte(px)
		if px >= 256 {
			dim = 0 // 0 means 256
		}
		out.Write([]byte{dim, dim, 0, 0})
		_ = binary.Write(&out, binary.LittleEndian, uint16(1))  // planes
		_ = binary.Write(&out, binary.LittleEndian, uint16(32)) // bits per pixel
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(png)))
		_ = binary.Write(&out, binary.LittleEndian, uint32(offset))
		offset += len(png)
	}
	for _, img := range images {
		out.Write(img)
	}
	return out.Bytes()
}
