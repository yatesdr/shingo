// robot-motion.js holds the two thresholds a scene map's comets read while
// robots move: the busy-floor calm and the pickup radius. Core's robot map
// (pages/dashboard-map.js) and the Edge station's robot panel
// (operator-robot-map.js) draw the same robots, so one copy here keeps them one
// floor (docs/shared-layer-promotion.md). Whether a robot is moving is Core's
// robot poll's word (shingo-core/engine/robot_motion.go), `moving` on the
// frames both pages read: judged from the frames a page got, every robot would
// draw parked until its second frame. A comet's leg (fetch hollow, carry
// solid) stays each page's own orderLeg.
// PIN: TestRobotMotion_OneDefinitionForBothSurfaces

// COMET_LIMIT: above this many moving orders the ambient view calms (no comets
// and no intent lines, just the robots), so a busy floor is not a mass of
// arrows. Counted per order moving with its robot moving, whether or not its
// path can be drawn.
export var COMET_LIMIT = 12;

// PICKUP_RADIUS: in median scene rows (the scene's scale); a robot this near
// its order's source is at it, which latches the carry leg.
export var PICKUP_RADIUS = 0.9;
