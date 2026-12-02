// scene-geom.js is the drawing substrate under a scene view: the world→screen
// projection, the cubic-Bezier arithmetic that makes a drawn aisle the driven
// aisle, the orientation rule, the key that decides what counts as one
// physical lane, and the shape a lane is drawn as. Pure geometry: numbers in;
// numbers, an SVG path string or an element's tag and attributes out; no DOM,
// no fetch, no module state, so two pages never share an orientation (the
// caller keeps it: makeProjector). Every surface that draws a scene projects
// with it (docs/ui-style-guide/17-javascript-primitives.md, "The scene
// modules"), so a change that moves a recorded vector changes them all.
// PIN: TestSceneGeomAgreesWithTheRecordedVectors

// makeProjector returns one page's world→screen projection. Y is negated
// (world Y is up, screen Y down) so the plant is not drawn upside down;
// rotate90 also turns that image 90° clockwise, so a plant taller than it is
// wide fills a landscape monitor instead of a thin central strip. The caller
// owns the decision (rotate90For, over the full plant). A fixture that is
// landscape reaches only the unrotated branch.
export function makeProjector(rotate90) {
    if (rotate90) return function (x, y) { return [y, x]; }; // 90° CW of the (x, −y) base image
    return function (x, y) { return [x, -y]; };
}

// rotate90For is the orientation decision: a plant taller than it is wide is
// turned so its long axis runs along screen X. The bounds are the whole
// scene's, every point and segment end, passed once: a zoomed-in region that
// happens to be tall, or one cell's positions, must not flip the map under the
// operator.
export function rotate90For(minX, maxX, minY, maxY) {
    return (maxY - minY) > (maxX - minX);
}

// turnedProjector is makeProjector for a chosen quarter turn clockwise of the
// (x, −y) base image: 0, 90, 180 or 270. Every turn is a rotation and none a
// mirror, so a map turned on a wall still reads as the floor it shows.
export function turnedProjector(deg) {
    if (deg === 180) return function (x, y) { return [-x, y]; };
    if (deg === 270) return function (x, y) { return [-y, -x]; };
    return makeProjector(deg === 90);
}

// mapTurn is the wall map's orientation: the quarter turn the display was set to,
// or with none set, the same decision rotate90For makes. The bounds are the full
// plant's, for the reason rotate90For gives.
export function mapTurn(chosen, minX, maxX, minY, maxY) {
    if (chosen === 0 || chosen === 90 || chosen === 180 || chosen === 270) return chosen;
    return rotate90For(minX, maxX, minY, maxY) ? 90 : 0;
}

// headingDeg is a world heading (radians) as an SVG rotate on a turned map.
export function headingDeg(angle, turn) {
    return -(angle * 180 / Math.PI) + turn;
}

// Squared distance — squared because every caller either compares it against
// another distance or against a squared threshold, and the square root is the
// expensive half.
export function dist2(p, q) { var dx = p.x - q.x, dy = p.y - q.y; return dx * dx + dy * dy; }

// isCoord is isFinite plus a type check, and the type check is the point:
// isFinite(null) is TRUE because null coerces to 0, and 0 is a real coordinate
// on a plant map. A JSON null on one handle would otherwise become a control
// point at the origin and sweep the lane across the floor — the same failure
// the all-zero sentinel exists to prevent, arriving one layer later.
export function isCoord(v) { return typeof v === 'number' && isFinite(v); }

// CUBIC_SAMPLES is the polyline resolution of a curved segment, measured
// (cubicLength) or drawn (scene-path.js): past the point where more samples
// change a lane's length in the third decimal.
export var CUBIC_SAMPLES = 24;

// cubicPoint evaluates the cubic Bezier p0 → (c[0],c[1]) → (c[2],c[3]) → p3
// at t. Endpoints are {x, y}; the handle pair is the flat 4-array the scene
// edge carries.
export function cubicPoint(p0, c, p3, t) {
    var mt = 1 - t, a = mt * mt * mt, b = 3 * mt * mt * t, d = 3 * mt * t * t, e = t * t * t;
    return {
        x: a * p0.x + b * c[0] + d * c[2] + e * p3.x,
        y: a * p0.y + b * c[1] + d * c[3] + e * p3.y
    };
}

// cubicLength is the driven distance along a curved segment. On a bowed lane
// the chord is up to 24% short, and a shortest path weighed by chords prefers
// a route the robot does not find shorter.
export function cubicLength(p0, c, p3) {
    var total = 0, prev = p0;
    for (var i = 1; i <= CUBIC_SAMPLES; i++) {
        var pt = cubicPoint(p0, c, p3, i / CUBIC_SAMPLES);
        total += Math.sqrt(dist2(prev, pt));
        prev = pt;
    }
    return total;
}

// cubicPathD spells one cubic segment as an SVG path `d`.
//
// SCREEN SPACE, all four points, each [x, y] — project the endpoints AND the
// handles, then build. A Bezier is affine-invariant, so the projected handles
// describe the projected curve exactly; there is no re-fitting to do, and a
// caller that projects the endpoints but not the handles gets a curve bending
// toward a point on the wrong side of the plant.
export function cubicPathD(p0, c1, c2, p3) {
    return 'M' + p0[0] + ' ' + p0[1] + 'C' + c1[0] + ' ' + c1[1] +
        ' ' + c2[0] + ' ' + c2[1] + ' ' + p3[0] + ' ' + p3[1];
}

// laneSpec is how a scene map draws one lane: a lane of scene-net.js's lanes
// ({a, b, h}: its two ends and its handles, or null, world) through a page's
// projector, as {tag, attrs} — a cubic <path> through its handles (fill none:
// SVG fills a path black by default), or a <line> when it has none. The
// caller makes the element and adds its own class and stroke; the robot map's
// aisles (scene-view.js drawAisles) and the localization board's lanes both
// draw a lane through here, so a lane is one shape on both.
export function laneSpec(lane, proj) {
    var pa = proj(lane.a.x, lane.a.y), pb = proj(lane.b.x, lane.b.y), h = lane.h;
    if (h) return { tag: 'path', attrs: { d: cubicPathD(pa, proj(h[0], h[1]), proj(h[2], h[3]), pb), fill: 'none' } };
    return { tag: 'line', attrs: { x1: pa[0], y1: pa[1], x2: pb[0], y2: pb[1] } };
}

// laneKey collapses the directed rows of one physical lane onto one key. A
// scene stores one row per direction a robot may drive a lane (two for most
// lanes, one for a one-way lane), so a walk of the rows straight through
// meets a two-way lane twice: drawn twice it double-strokes the aisle, and a
// per-lane tally double-counts the network. The key is symmetric,
// laneKey(a, b) === laneKey(b, a), so it says only which rows are one lane;
// which row survives a dedup is the caller's first, its handles turned to run
// the way the caller draws the lane (scene-net.js laneList).
export function laneKey(a, b) {
    return a < b ? a + '_' + b : b + '_' + a;
}
