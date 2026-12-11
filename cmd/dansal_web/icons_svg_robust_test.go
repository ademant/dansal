package main

import "testing"

// #2124: a malformed or self-referencing uploaded SVG favicon must give an
// error or a picture, never a panic or a stack overflow (oksvg fixes of
// December 2026).
func TestIconRenderHostileSVG(t *testing.T) {
	for name, svg := range map[string]string{
		"malformed colour": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="rgb(300,x"/><stop stop-color="#zz" offset="0"/></svg>`,
		"recursive use": `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 10 10">` +
			`<defs><g id="a"><use xlink:href="#b"/></g><g id="b"><use xlink:href="#a"/></g></defs><use xlink:href="#a"/></svg>`,
		"self use": `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 10 10"><g id="s"><use xlink:href="#s"/></g></svg>`,
	} {
		t.Run(name, func(t *testing.T) {
			s := &iconSource{svg: []byte(svg), cache: map[string][]byte{}}
			if _, err := s.png(32, false); err != nil {
				t.Logf("error (fine): %v", err)
			}
		})
	}
}
