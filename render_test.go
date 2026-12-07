package main

import (
	"strings"
	"testing"
)

func renderForTest(t *testing.T, src string) string {
	t.Helper()
	html, err := renderMarkdownBytes([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return string(html)
}

func TestRenderMarkdownRemovesActiveContent(t *testing.T) {
	src := "# Doc\n\n" +
		"<img src=\"x.png\" onerror=\"run()\">\n\n" +
		"<script>run()</script>\n\n" +
		"[md link](javascript:run())\n\n" +
		"<a href=\"JavaScript:run()\">html link</a>\n\n" +
		"<iframe src=\"https://example.com\"></iframe>\n\n" +
		"<svg onload=\"run()\"><circle r=\"1\"/></svg>\n\n" +
		"<object data=\"x.swf\"></object><embed src=\"x.swf\">\n\n" +
		"<style>body{display:none}</style>\n\n" +
		"<form action=\"/save\"><button>go</button></form>\n\n" +
		"<div onclick=\"run()\" style=\"position:fixed\">box</div>\n"
	html := strings.ToLower(renderForTest(t, src))
	for _, banned := range []string{
		"<script", "run()", "javascript:", "onerror", "onload", "onclick",
		"<iframe", "<svg", "<object", "<embed", "<style", "position:fixed", "<form", "<button",
	} {
		if strings.Contains(html, banned) {
			t.Errorf("rendered HTML contains %q:\n%s", banned, html)
		}
	}
}

func TestRenderMarkdownKeepsGitHubFeatures(t *testing.T) {
	src := "<div align=\"center\">\n<h3 align=\"center\">Name</h3>\n</div>\n\n" +
		"<p align=\"center\"><img src=\"assets/logo.png\" width=\"120\" height=\"40\" align=\"left\" alt=\"logo\"></p>\n\n" +
		"# Intro\n\n" +
		"- [x] done\n\n" +
		"| Left | Center |\n|:-----|:------:|\n| a | b |\n\n" +
		"```go\nfunc main() {}\n```\n\n" +
		"```mermaid\ngraph TD\n  A-->B\n```\n\n" +
		"<details open>\n<summary>More</summary>\n\n" +
		"Press <kbd>Ctrl</kbd>, H<sub>2</sub>O, x<sup>2</sup>, note<sup id=\"ref-1\"><a href=\"#note-1\">1</a></sup>.\n\n" +
		"</details>\n\n" +
		"See [setup](docs/setup.md) and [intro](#intro).\n\n" +
		"![dot](data:image/png;base64,iVBORw0KGgo=)\n\n" +
		"<ol><li id=\"note-1\">The note.</li></ol>\n"
	html := renderForTest(t, src)
	for _, want := range []string{
		`<div align="center">`,
		`<h3 align="center">Name</h3>`,
		`<p align="center"><img src="assets/logo.png" width="120" height="40" align="left" alt="logo"></p>`,
		`<h1 id="intro">Intro</h1>`,
		`<ul class="contains-task-list">`,
		`<li class="task-list-item"><input type="checkbox" class="task-list-item-checkbox" data-task=`,
		`<th style="text-align: center">Center</th>`,
		`<pre class="chroma"><code><span class="line"><span class="cl"><span class="kd">func</span>`,
		"<pre class=\"mermaid\">graph TD\n  A--&gt;B</pre>",
		`<details open="">`,
		`<summary>More</summary>`,
		`<kbd>Ctrl</kbd>`,
		`<sub>2</sub>`,
		`<sup id="ref-1"><a href="#note-1"`,
		`<li id="note-1">`,
		`<a href="docs/setup.md"`,
		`<a href="#intro"`,
		`<img src="data:image/png;base64,iVBORw0KGgo=" alt="dot">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered HTML lacks %q:\n%s", want, html)
		}
	}
}
