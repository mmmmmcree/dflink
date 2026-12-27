package kvm

import "math"

func clampInt(v, lo, hi int) int {
	if lo > hi {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampOvershootLimit(v, maxOvershoot int) int16 {
	if maxOvershoot <= 0 {
		return ClampInt16(v)
	}
	if v > maxOvershoot {
		return int16(maxOvershoot)
	}
	if v < -maxOvershoot {
		return int16(-maxOvershoot)
	}
	return int16(v)
}

func rectContainsPoint(r Rect, x, y int) bool {
	return r.W > 0 && r.H > 0 && x >= r.X && x < r.X+r.W && y >= r.Y && y < r.Y+r.H
}

func monitorStrictlyContaining(monitors []Rect, x, y int) (Rect, bool) {
	for _, m := range monitors {
		if rectContainsPoint(m, x, y) {
			return m, true
		}
	}
	return Rect{}, false
}

func nearestMonitor(monitors []Rect, x, y int) (Rect, bool) {
	var best Rect
	bestDist := int64(0)
	found := false
	for _, m := range monitors {
		if m.W <= 0 || m.H <= 0 {
			continue
		}
		cx, cy := m.ClampPoint(x, y)
		dx := int64(x - cx)
		dy := int64(y - cy)
		d := dx*dx + dy*dy
		if !found || d < bestDist {
			best = m
			bestDist = d
			found = true
		}
	}
	return best, found
}

// HasNeighborMonitorAcross reports whether another monitor lies directly across
// edge from point (x, y) on cur.
func HasNeighborMonitorAcross(monitors []Rect, cur Rect, edge Edge, x, y int) bool {
	if len(monitors) <= 1 || cur.W <= 0 || cur.H <= 0 {
		return false
	}
	px, py := cur.ClampPoint(x, y)
	var tx, ty int
	switch edge {
	case EdgeLeft:
		tx, ty = cur.X-1, py
	case EdgeRight:
		tx, ty = cur.X+cur.W, py
	case EdgeUp:
		tx, ty = px, cur.Y-1
	case EdgeDown:
		tx, ty = px, cur.Y+cur.H
	default:
		return false
	}
	for _, m := range monitors {
		if m == cur {
			continue
		}
		if rectContainsPoint(m, tx, ty) {
			return true
		}
	}
	return false
}

func edgeSpan(monitors []Rect, union Rect, cur Rect, edge Edge) (minCoord, maxCoord int) {
	switch edge {
	case EdgeUp, EdgeDown:
		return union.X, union.X + union.W
	case EdgeLeft:
		if cur.W > 0 && cur.H > 0 && cur.X > union.X {
			return cur.Y, cur.Y + cur.H
		}
		found := false
		minY, maxY := 0, 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 || m.X != union.X {
				continue
			}
			if !found || m.Y < minY {
				minY = m.Y
			}
			if !found || m.Y+m.H > maxY {
				maxY = m.Y + m.H
			}
			found = true
		}
		if found {
			return minY, maxY
		}
		if cur.W > 0 && cur.H > 0 {
			return cur.Y, cur.Y + cur.H
		}
		return union.Y, union.Y + union.H
	case EdgeRight:
		if cur.W > 0 && cur.H > 0 && cur.X+cur.W < union.X+union.W {
			return cur.Y, cur.Y + cur.H
		}
		found := false
		minY, maxY := 0, 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 || m.X+m.W != union.X+union.W {
				continue
			}
			if !found || m.Y < minY {
				minY = m.Y
			}
			if !found || m.Y+m.H > maxY {
				maxY = m.Y + m.H
			}
			found = true
		}
		if found {
			return minY, maxY
		}
		if cur.W > 0 && cur.H > 0 {
			return cur.Y, cur.Y + cur.H
		}
		return union.Y, union.Y + union.H
	default:
		return 0, 0
	}
}

// OuterEdgeNormPos normalizes point (x, y) into [0, 1] along the outer perimeter
// corresponding to edge (avoiding dead-space distortion on asymmetric monitors).
func OuterEdgeNormPos(monitors []Rect, union Rect, cur Rect, edge Edge, x, y int) float64 {
	if len(monitors) <= 1 {
		return union.EdgeNormPos(edge, x, y)
	}
	minC, maxC := edgeSpan(monitors, union, cur, edge)
	span := maxC - minC - 1
	if span <= 0 {
		return 0.5
	}
	var coord int
	switch edge {
	case EdgeUp, EdgeDown:
		coord = x
	case EdgeLeft, EdgeRight:
		coord = y
	default:
		return 0.5
	}
	return ClampFloat(float64(coord-minC)/float64(span), 0, 1)
}

func intervalDist(v, lo, hiExcl int) int {
	if hiExcl <= lo {
		return 0
	}
	if v < lo {
		return lo - v
	}
	if v >= hiExcl {
		return v - (hiExcl - 1)
	}
	return 0
}

// OuterEdgeEntryPoint maps a normalized [0, 1] coordinate onto a real monitor's
// interior pixel along edge, never landing in dead void of an asymmetric union box.
func OuterEdgeEntryPoint(monitors []Rect, union Rect, edge Edge, normPos float64, inset int) (int, int) {
	if len(monitors) <= 1 {
		return union.EdgeEntryPoint(edge, normPos, inset)
	}
	normPos = ClampFloat(normPos, 0, 1)
	if inset < 1 {
		inset = 1
	}
	minC, maxC := edgeSpan(monitors, union, Rect{}, edge)
	span := maxInt(maxC-minC-1, 0)
	target := minC + int(math.Round(normPos*float64(span)))

	switch edge {
	case EdgeDown:
		var best Rect
		found := false
		bestDist := 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 {
				continue
			}
			d := intervalDist(target, m.X, m.X+m.W)
			if !found || d < bestDist || (d == bestDist && m.Y+m.H > best.Y+best.H) {
				best = m
				bestDist = d
				found = true
			}
		}
		if !found {
			return union.EdgeEntryPoint(edge, normPos, inset)
		}
		x := clampInt(target, best.X+1, maxInt(best.X+1, best.X+best.W-2))
		return best.ClampPoint(x, best.Y+best.H-1-inset)

	case EdgeUp:
		var best Rect
		found := false
		bestDist := 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 {
				continue
			}
			d := intervalDist(target, m.X, m.X+m.W)
			if !found || d < bestDist || (d == bestDist && m.Y < best.Y) {
				best = m
				bestDist = d
				found = true
			}
		}
		if !found {
			return union.EdgeEntryPoint(edge, normPos, inset)
		}
		x := clampInt(target, best.X+1, maxInt(best.X+1, best.X+best.W-2))
		return best.ClampPoint(x, best.Y+inset)

	case EdgeLeft:
		var best Rect
		found := false
		bestDist := 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 {
				continue
			}
			d := intervalDist(target, m.Y, m.Y+m.H)
			if !found || d < bestDist || (d == bestDist && m.X < best.X) {
				best = m
				bestDist = d
				found = true
			}
		}
		if !found {
			return union.EdgeEntryPoint(edge, normPos, inset)
		}
		y := clampInt(target, best.Y+1, maxInt(best.Y+1, best.Y+best.H-2))
		return best.ClampPoint(best.X+inset, y)

	case EdgeRight:
		var best Rect
		found := false
		bestDist := 0
		for _, m := range monitors {
			if m.W <= 0 || m.H <= 0 {
				continue
			}
			d := intervalDist(target, m.Y, m.Y+m.H)
			if !found || d < bestDist || (d == bestDist && m.X+m.W > best.X+best.W) {
				best = m
				bestDist = d
				found = true
			}
		}
		if !found {
			return union.EdgeEntryPoint(edge, normPos, inset)
		}
		y := clampInt(target, best.Y+1, maxInt(best.Y+1, best.Y+best.H-2))
		return best.ClampPoint(best.X+best.W-1-inset, y)

	default:
		return union.Center()
	}
}

func activeMonitorForPoint(monitors []Rect, union Rect, x, y, lx, ly int) Rect {
	if m, ok := monitorStrictlyContaining(monitors, x, y); ok {
		return m
	}
	if m, ok := monitorStrictlyContaining(monitors, lx, ly); ok {
		return m
	}
	if m, ok := nearestMonitor(monitors, x, y); ok {
		return m
	}
	return union
}

// DetectOuterEdgeHit checks whether moving from (lx, ly) to (x, y) crosses or presses
// against a real outer monitor edge enabled in mask (ignoring internal monitor seams).
func DetectOuterEdgeHit(monitors []Rect, union Rect, mask uint8, x, y, lx, ly int, maxOvershoot int) (hit Edge, norm float64, overDX, overDY int16) {
	if mask == 0 {
		return EdgeNone, 0.5, 0, 0
	}
	cur := activeMonitorForPoint(monitors, union, x, y, lx, ly)
	if HasLeaveEdge(mask, EdgeLeft) && x < cur.X && !HasNeighborMonitorAcross(monitors, cur, EdgeLeft, x, y) {
		hit = EdgeLeft
		overDX = clampOvershootLimit(x-cur.X, maxOvershoot)
	} else if HasLeaveEdge(mask, EdgeRight) && x > cur.X+cur.W-1 && !HasNeighborMonitorAcross(monitors, cur, EdgeRight, x, y) {
		hit = EdgeRight
		overDX = clampOvershootLimit(x-(cur.X+cur.W-1), maxOvershoot)
	} else if HasLeaveEdge(mask, EdgeUp) && y < cur.Y && !HasNeighborMonitorAcross(monitors, cur, EdgeUp, x, y) {
		hit = EdgeUp
		overDY = clampOvershootLimit(y-cur.Y, maxOvershoot)
	} else if HasLeaveEdge(mask, EdgeDown) && y > cur.Y+cur.H-1 && !HasNeighborMonitorAcross(monitors, cur, EdgeDown, x, y) {
		hit = EdgeDown
		overDY = clampOvershootLimit(y-(cur.Y+cur.H-1), maxOvershoot)
	} else if HasLeaveEdge(mask, EdgeLeft) && x == cur.X && x <= lx && !HasNeighborMonitorAcross(monitors, cur, EdgeLeft, x, y) {
		hit = EdgeLeft
	} else if HasLeaveEdge(mask, EdgeRight) && x == cur.X+cur.W-1 && x >= lx && !HasNeighborMonitorAcross(monitors, cur, EdgeRight, x, y) {
		hit = EdgeRight
	} else if HasLeaveEdge(mask, EdgeUp) && y == cur.Y && y <= ly && !HasNeighborMonitorAcross(monitors, cur, EdgeUp, x, y) {
		hit = EdgeUp
	} else if HasLeaveEdge(mask, EdgeDown) && y == cur.Y+cur.H-1 && y >= ly && !HasNeighborMonitorAcross(monitors, cur, EdgeDown, x, y) {
		hit = EdgeDown
	}
	if hit == EdgeNone {
		return EdgeNone, 0.5, 0, 0
	}
	cx, cy := cur.ClampPoint(x, y)
	norm = OuterEdgeNormPos(monitors, union, cur, hit, cx, cy)
	return hit, norm, overDX, overDY
}

// CheckMonitorsLeaveEdge checks whether virtual pointer motion (vx,vy) -> (nx,ny)
// crosses an enabled outer edge of the current monitor (ignoring internal seams).
func CheckMonitorsLeaveEdge(monitors []Rect, union Rect, mask uint8, vx, vy, nx, ny float64) (Edge, float64) {
	if mask == 0 {
		return EdgeNone, 0.5
	}
	rx, ry := int(math.Round(vx)), int(math.Round(vy))
	cur := activeMonitorForPoint(monitors, union, rx, ry, rx, ry)
	var hit Edge
	if HasLeaveEdge(mask, EdgeLeft) && nx < float64(cur.X) && !HasNeighborMonitorAcross(monitors, cur, EdgeLeft, rx, ry) {
		hit = EdgeLeft
	} else if HasLeaveEdge(mask, EdgeRight) && nx >= float64(cur.X+cur.W) && !HasNeighborMonitorAcross(monitors, cur, EdgeRight, rx, ry) {
		hit = EdgeRight
	} else if HasLeaveEdge(mask, EdgeUp) && ny < float64(cur.Y) && !HasNeighborMonitorAcross(monitors, cur, EdgeUp, rx, ry) {
		hit = EdgeUp
	} else if HasLeaveEdge(mask, EdgeDown) && ny >= float64(cur.Y+cur.H) && !HasNeighborMonitorAcross(monitors, cur, EdgeDown, rx, ry) {
		hit = EdgeDown
	}
	if hit == EdgeNone {
		return EdgeNone, 0.5
	}
	return hit, OuterEdgeNormPos(monitors, union, cur, hit, rx, ry)
}

// ClampFloatToMonitors keeps (nx, ny) inside the union of monitors while allowing
// seamless crossings across internal monitor seams.
func ClampFloatToMonitors(monitors []Rect, union Rect, vx, vy, nx, ny float64) (float64, float64) {
	if len(monitors) <= 1 {
		return ClampFloat(nx, float64(union.X), float64(union.X+maxInt(union.W-1, 0))),
			ClampFloat(ny, float64(union.Y), float64(union.Y+maxInt(union.H-1, 0)))
	}
	if _, ok := monitorStrictlyContaining(monitors, int(math.Round(nx)), int(math.Round(ny))); ok {
		return nx, ny
	}
	rx, ry := int(math.Round(vx)), int(math.Round(vy))
	cur, ok := monitorStrictlyContaining(monitors, rx, ry)
	if !ok {
		cur, ok = nearestMonitor(monitors, int(math.Round(nx)), int(math.Round(ny)))
		if !ok {
			cur = union
		}
	}
	return ClampFloat(nx, float64(cur.X), float64(cur.X+maxInt(cur.W-1, 0))),
		ClampFloat(ny, float64(cur.Y), float64(cur.Y+maxInt(cur.H-1, 0)))
}
