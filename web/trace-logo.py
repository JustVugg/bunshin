#!/usr/bin/env python3
"""Turns the logo picture into vector outlines.

    python3 web/trace-logo.py PICTURE.png      (needs opencv and numpy)

Writes web/logo.json: the outlines of the mascot and of the word, used by web/build.py to
make every logo file and the marks inside the pages. Run it only when the artwork changes.
"""
import json, os, sys
import cv2, numpy as np

g = cv2.imread(sys.argv[1], cv2.IMREAD_GRAYSCALE)
g = cv2.resize(g, None, fx=3, fy=3, interpolation=cv2.INTER_CUBIC)
g = cv2.GaussianBlur(g, (0, 0), 3.0)
_, bw = cv2.threshold(g, 128, 255, cv2.THRESH_BINARY_INV)
contours, tree = cv2.findContours(bw, cv2.RETR_CCOMP, cv2.CHAIN_APPROX_NONE)
S = 1000.0 / bw.shape[1]  # the whole picture becomes 1000 units wide


def outline(c):
    # Many short straight segments, closer than half a pixel of the enlarged picture to the
    # true edge. Unlike a spline they cannot overshoot at the square ends of the letters,
    # and at any size a logo is shown they read as curves.
    p = cv2.approxPolyDP(c, 0.45, True)[:, 0, :].astype(float) * S
    if len(p) < 3:
        return ''
    return 'M' + 'L'.join('%.1f %.1f' % (x, y) for x, y in p) + 'Z'


shapes = []
for i, c in enumerate(contours):
    if cv2.contourArea(c) < 900:
        continue
    x, y, w, h = cv2.boundingRect(c)
    shapes.append((x * S, y * S, w * S, h * S, outline(c), tree[0][i][3]))
first = min((s for s in shapes if s[5] == -1), key=lambda s: s[0])  # the mascot is the leftmost shape
edge = first[0] + first[2] + 1
box = lambda ss: [round(v, 1) for v in (min(s[0] for s in ss), min(s[1] for s in ss), max(s[0] + s[2] for s in ss), max(s[1] + s[3] for s in ss))]
mark, word = [s for s in shapes if s[0] + s[2] <= edge], [s for s in shapes if s[0] > edge]
out = {'mark': ''.join(s[4] for s in mark), 'word': ''.join(s[4] for s in word), 'mark_box': box(mark), 'word_box': box(word), 'box': box(shapes)}
json.dump(out, open(os.path.join(os.path.dirname(os.path.abspath(__file__)), 'logo.json'), 'w'))
print('mascot', out['mark_box'], 'word', out['word_box'], len(out['mark']) + len(out['word']), 'bytes')
