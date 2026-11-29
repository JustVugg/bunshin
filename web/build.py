#!/usr/bin/env python3
"""Builds the logo files and the two self-contained pages from their sources.

    python3 web/build.py        (or: make pages)

Reads web/logo.json (the outlines of the mascot and of the word, made by trace-logo.py),
web/console.html and web/site.html, and writes assets/*.svg, internal/console/web/index.html
and site/index.html. Nothing is fetched from anywhere.
"""
import json, os, re, urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.dirname(HERE)
L = json.load(open(HERE + '/logo.json'))
INK, PAPER = '#09090b', '#fafafa'


def svg(paths, box, fill, pad, extra='', title='bunshin'):
    x0, y0, x1, y1 = box
    view = f'{x0 - pad:.1f} {y0 - pad:.1f} {x1 - x0 + 2 * pad:.1f} {y1 - y0 + 2 * pad:.1f}'
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="{view}"><title>{title}</title>{extra}'
            f'<path fill="{fill}" fill-rule="evenodd" d="{paths}"/></svg>\n')


def icon(size=None):
    # The mascot in white on a black rounded square.
    x0, y0, x1, y1 = L['mark_box']
    side, cx, cy = max(x1 - x0, y1 - y0) * 1.5, (x0 + x1) / 2, (y0 + y1) / 2
    wh = f' width="{size}" height="{size}"' if size else ''
    return (f'<svg xmlns="http://www.w3.org/2000/svg"{wh} viewBox="{cx - side / 2:.1f} {cy - side / 2:.1f} {side:.1f} {side:.1f}">'
            f'<title>bunshin</title><rect x="{cx - side / 2:.1f}" y="{cy - side / 2:.1f}" width="{side:.1f}" height="{side:.1f}" '
            f'rx="{side * 0.22:.1f}" fill="{INK}"/><path fill="#ffffff" fill-rule="evenodd" d="{L["mark"]}"/></svg>\n')


os.makedirs(OUT + '/assets', exist_ok=True)
both = L['mark'] + L['word']
open(OUT + '/assets/bunshin-logo.svg', 'w').write(svg(both, L['box'], INK, 12))
open(OUT + '/assets/bunshin-logo-dark.svg', 'w').write(svg(both, L['box'], PAPER, 12))
open(OUT + '/assets/bunshin-mark.svg', 'w').write(svg(L['mark'], L['mark_box'], INK, 6))
open(OUT + '/assets/bunshin-mark-dark.svg', 'w').write(svg(L['mark'], L['mark_box'], PAPER, 6))
open(OUT + '/assets/bunshin-icon.svg', 'w').write(icon(512))


def inline(paths, box, cls, pad=2):
    # Inside a page the logo takes the colour of the text around it.
    x0, y0, x1, y1 = box
    return (f'<svg class="{cls}" viewBox="{x0 - pad:.1f} {y0 - pad:.1f} {x1 - x0 + 2 * pad:.1f} {y1 - y0 + 2 * pad:.1f}" '
            f'aria-hidden="true"><path fill-rule="evenodd" d="{paths}"/></svg>')


fills = {
    '{{LOGO}}': inline(both, L['box'], 'full'),
    '{{MARK}}': inline(L['mark'], L['mark_box'], 'mark'),
    '{{FAVICON}}': urllib.parse.quote(icon(64).strip(), safe="/:=' "),
}
for src, dst in [('console.html', OUT + '/internal/console/web/index.html'), ('site.html', OUT + '/site/index.html')]:
    html = open(HERE + '/' + src, encoding='utf-8').read()
    for key, value in fills.items():
        html = html.replace(key, value)
    left = re.findall(r'\{\{\w+\}\}', html)
    assert not left, left
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    open(dst, 'w', encoding='utf-8').write(html)
    print('wrote', dst, len(html))
