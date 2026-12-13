package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
)

// 托盘图标在运行时画出来，免得维护一堆 PNG：沿用网页的三角组网标志。
// macOS 用模板图标（黑色 + 透明度，系统自动适配深浅色菜单栏）；Windows 用彩色图标。

type shape interface{ dist(x, y float64) float64 }

type seg struct{ x1, y1, x2, y2, w float64 }

func (s seg) dist(x, y float64) float64 {
	dx, dy := s.x2-s.x1, s.y2-s.y1
	t := ((x-s.x1)*dx + (y-s.y1)*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(x-(s.x1+t*dx), y-(s.y1+t*dy)) - s.w/2
}

type circle struct{ cx, cy, r float64 }

func (c circle) dist(x, y float64) float64 { return math.Hypot(x-c.cx, y-c.cy) - c.r }

type rect struct{ x1, y1, x2, y2 float64 }

func (r rect) dist(x, y float64) float64 {
	dx := math.Max(r.x1-x, x-r.x2)
	dy := math.Max(r.y1-y, y-r.y2)
	if dx < 0 && dy < 0 {
		return math.Max(dx, dy)
	}
	return math.Hypot(math.Max(dx, 0), math.Max(dy, 0))
}

// layer 是一组同色的形状。
type layer struct {
	c      color.NRGBA
	shapes []shape
}

// render 以 64×64 的设计坐标绘制 size×size 的图标（4×4 超采样抗锯齿）。
func render(size int, layers []layer) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	scale := 64 / float64(size)
	const ss = 4
	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var r, g, b, a float64
			for _, l := range layers {
				hit := 0
				for sy := 0; sy < ss; sy++ {
					for sx := 0; sx < ss; sx++ {
						x := (float64(px) + (float64(sx)+0.5)/ss) * scale
						y := (float64(py) + (float64(sy)+0.5)/ss) * scale
						for _, s := range l.shapes {
							if s.dist(x, y) <= 0 {
								hit++
								break
							}
						}
					}
				}
				cov := float64(hit) / (ss * ss) * float64(l.c.A) / 255
				// 自下而上叠加（source-over）
				na := cov + a*(1-cov)
				if na > 0 {
					r = (float64(l.c.R)*cov + r*a*(1-cov)) / na
					g = (float64(l.c.G)*cov + g*a*(1-cov)) / na
					b = (float64(l.c.B)*cov + b*a*(1-cov)) / na
				}
				a = na
			}
			img.SetNRGBA(px, py, color.NRGBA{uint8(r), uint8(g), uint8(b), uint8(math.Round(a * 255))})
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

// markShapes 是标志的线和节点。
func markShapes(lw float64) []shape {
	return []shape{
		seg{32, 9, 10, 44, lw}, seg{32, 9, 54, 44, lw},
		seg{10, 44, 32, 55, lw}, seg{54, 44, 32, 55, lw},
		seg{10, 44, 32, 34, lw}, seg{54, 44, 32, 34, lw}, seg{32, 9, 32, 34, lw},
		circle{32, 10, 7}, circle{10, 44, 7}, circle{54, 44, 7}, circle{32, 34, 6},
	}
}

// templateIcon 是 macOS 菜单栏模板图标：已连接时不透明，未连接时半透明。
func templateIcon(connected bool) []byte {
	alpha := uint8(255)
	if !connected {
		alpha = 110
	}
	return render(44, []layer{{color.NRGBA{0, 0, 0, alpha}, markShapes(4.5)}})
}

// colorIcon 是 Windows 托盘图标：蓝色底 + 白色标志，右下角圆点表示状态。
func colorIcon(state string) []byte {
	ink := color.NRGBA{0x28, 0x59, 0xED, 255}
	white := color.NRGBA{255, 255, 255, 255}
	var dot color.NRGBA
	switch state {
	case "on":
		dot = color.NRGBA{0x4C, 0xC3, 0x8A, 255}
	case "wait":
		dot = color.NRGBA{0xE3, 0xA3, 0x3B, 255}
	default:
		dot = color.NRGBA{0x9A, 0xA6, 0xAE, 255}
		white = color.NRGBA{0xB8, 0xC2, 0xC8, 255}
	}
	bg := roundRect(2, 2, 62, 62, 12)
	return render(32, []layer{
		{ink, []shape{bg}},
		{white, scaled(markShapes(5), 0.74, 30, 27)},
		{ink, []shape{circle{50, 50, 14}}},
		{dot, []shape{circle{50, 50, 10}}},
	})
}

type rrect struct{ x1, y1, x2, y2, r float64 }

func roundRect(x1, y1, x2, y2, r float64) shape { return rrect{x1, y1, x2, y2, r} }

func (q rrect) dist(x, y float64) float64 {
	return rect{q.x1 + q.r, q.y1 + q.r, q.x2 - q.r, q.y2 - q.r}.dist(x, y) - q.r
}

type scaledShape struct {
	s         shape
	k, cx, cy float64
}

func (t scaledShape) dist(x, y float64) float64 {
	return t.s.dist((x-t.cx)/t.k+32, (y-t.cy)/t.k+32) * t.k
}

func scaled(ss []shape, k, cx, cy float64) []shape {
	out := make([]shape, len(ss))
	for i, s := range ss {
		out[i] = scaledShape{s, k, cx, cy}
	}
	return out
}

// appIcon 是应用图标（macOS .app、关于窗口等）：圆角蓝色底 + 白色标志。
func appIcon(size int) []byte {
	return render(size, []layer{
		{color.NRGBA{0x28, 0x59, 0xED, 255}, []shape{roundRect(6, 6, 58, 58, 11.5)}},
		{color.NRGBA{255, 255, 255, 255}, scaled(markShapes(4.5), 0.66, 32, 32)},
	})
}

// writeIconset 把各尺寸的应用图标写成 macOS iconset 目录（打包脚本再用 iconutil 转成 .icns）。
func writeIconset(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, s := range []int{16, 32, 128, 256, 512} {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d.png", s, s)), appIcon(s), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon_%dx%d@2x.png", s, s)), appIcon(s*2), 0o644); err != nil {
			return err
		}
	}
	return nil
}
