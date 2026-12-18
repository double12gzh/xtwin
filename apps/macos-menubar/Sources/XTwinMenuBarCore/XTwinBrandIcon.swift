import AppKit
import CoreGraphics
import Foundation

/// Vector renderers for the official XTwin `> <` brand logo across menu bar and badge surfaces.
public enum XTwinBrandIcon {
    /// Renders the full-color rounded XTwin brand badge for the macOS Menu Bar
    /// (matching `docs/public/logo-icon.svg`, `isTemplate = false`).
    ///
    /// - `.green`: full-opacity colorful brand badge
    /// - `.yellow`: full-opacity brand badge with a yellow status dot at bottom-right
    /// - `.red`: dimmed (55% alpha) brand badge with a red status dot at bottom-right
    public static func menuBarImage(level: HealthIndicatorLevel) -> NSImage {
        let size = NSSize(width: 18, height: 18)
        let image = NSImage(size: size, flipped: true) { rect in
            guard let ctx = NSGraphicsContext.current?.cgContext else {
                return false
            }

            ctx.saveGState()
            if level == .red {
                ctx.setAlpha(0.55)
            }
            drawFullColorLogo(in: ctx, rect: rect, outerInsetRatio: 0.0)
            ctx.restoreGState()

            if level == .yellow || level == .red {
                let dotDiameter: CGFloat = 4.6
                let ringDiameter: CGFloat = dotDiameter + 2.0
                let center = CGPoint(x: rect.maxX - 3.1, y: rect.maxY - 3.1)

                ctx.saveGState()
                ctx.setFillColor(cgColor(hex: 0x0D1322))
                ctx.fillEllipse(in: CGRect(
                    x: center.x - ringDiameter / 2.0,
                    y: center.y - ringDiameter / 2.0,
                    width: ringDiameter,
                    height: ringDiameter
                ))

                let dotColor = (level == .yellow) ? NSColor.systemYellow.cgColor : NSColor.systemRed.cgColor
                ctx.setFillColor(dotColor)
                ctx.fillEllipse(in: CGRect(
                    x: center.x - dotDiameter / 2.0,
                    y: center.y - dotDiameter / 2.0,
                    width: dotDiameter,
                    height: dotDiameter
                ))
                ctx.restoreGState()
            }

            return true
        }
        image.isTemplate = false
        return image
    }

    /// Renders the full-color XTwin brand tile matching `docs/public/logo-icon.svg`.
    public static func appBadgeImage(size: CGFloat = 18) -> NSImage {
        let canvasSize = NSSize(width: size, height: size)
        let image = NSImage(size: canvasSize, flipped: true) { rect in
            guard let ctx = NSGraphicsContext.current?.cgContext else {
                return false
            }
            drawFullColorLogo(in: ctx, rect: rect, outerInsetRatio: 0.0)
            return true
        }
        image.isTemplate = false
        return image
    }

    /// Draws the full-color XTwin rounded-tile `> <` logo into a CoreGraphics context
    /// using top-left coordinates (matching SVG `viewBox="0 0 128 128"`).
    static func drawFullColorLogo(in ctx: CGContext, rect: CGRect, outerInsetRatio: CGFloat = 0.0) {
        let inset = min(rect.width, rect.height) * outerInsetRatio
        let target = rect.insetBy(dx: inset, dy: inset)
        let scale = min(target.width, target.height) / 128.0
        let ox = target.minX + (target.width - 128.0 * scale) / 2.0
        let oy = target.minY + (target.height - 128.0 * scale) / 2.0

        func pt(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
            CGPoint(x: ox + x * scale, y: oy + y * scale)
        }

        let colorSpace = CGColorSpaceCreateDeviceRGB()

        // 1. Rounded tile background (#131B2E -> #0D1322) + subtle border (#2B3954)
        let tileRect = CGRect(x: ox + 4.0 * scale, y: oy + 4.0 * scale, width: 120.0 * scale, height: 120.0 * scale)
        let cornerRadius = 28.0 * scale
        let tilePath = CGPath(roundedRect: tileRect, cornerWidth: cornerRadius, cornerHeight: cornerRadius, transform: nil)

        ctx.saveGState()
        ctx.addPath(tilePath)
        ctx.clip()
        if let tileGrad = makeLinearGradient(
            colorSpace: colorSpace,
            startHex: 0x131B2E,
            endHex: 0x0D1322
        ) {
            ctx.drawLinearGradient(tileGrad, start: pt(16, 8), end: pt(112, 120), options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
        }
        ctx.restoreGState()

        ctx.saveGState()
        ctx.addPath(tilePath)
        ctx.setStrokeColor(cgColor(hex: 0x2B3954))
        ctx.setLineWidth(2.0 * scale)
        ctx.strokePath()
        ctx.restoreGState()

        // 2. Inner chevrons transformed with translate(20, 20) scale(0.6875)
        let innerScale = scale * 0.6875
        let innerOx = ox + 20.0 * scale
        let innerOy = oy + 20.0 * scale

        func innerPt(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
            CGPoint(x: innerOx + x * innerScale, y: innerOy + y * innerScale)
        }

        let leftPath = CGMutablePath()
        leftPath.move(to: innerPt(27, 27))
        leftPath.addLine(to: innerPt(53.5, 64))
        leftPath.addLine(to: innerPt(27, 101))

        drawGradientStroke(
            in: ctx,
            path: leftPath,
            lineWidth: 15.5 * innerScale,
            colorSpace: colorSpace,
            startHex: 0x38BDF8,
            endHex: 0x4F8CFF,
            gradStart: innerPt(20, 22),
            gradEnd: innerPt(60, 106)
        )

        let rightPath = CGMutablePath()
        rightPath.move(to: innerPt(101, 27))
        rightPath.addLine(to: innerPt(74.5, 64))
        rightPath.addLine(to: innerPt(101, 101))

        drawGradientStroke(
            in: ctx,
            path: rightPath,
            lineWidth: 15.5 * innerScale,
            colorSpace: colorSpace,
            startHex: 0x6366F1,
            endHex: 0x8B5CF6,
            gradStart: innerPt(68, 22),
            gradEnd: innerPt(108, 106)
        )
    }

    private static func drawGradientStroke(
        in ctx: CGContext,
        path: CGPath,
        lineWidth: CGFloat,
        colorSpace: CGColorSpace,
        startHex: UInt32,
        endHex: UInt32,
        gradStart: CGPoint,
        gradEnd: CGPoint
    ) {
        let stroked = path.copy(
            strokingWithWidth: lineWidth,
            lineCap: .round,
            lineJoin: .round,
            miterLimit: 4.0
        )
        ctx.saveGState()
        ctx.addPath(stroked)
        ctx.clip()
        if let grad = makeLinearGradient(colorSpace: colorSpace, startHex: startHex, endHex: endHex) {
            ctx.drawLinearGradient(grad, start: gradStart, end: gradEnd, options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
        }
        ctx.restoreGState()
    }

    private static func makeLinearGradient(colorSpace: CGColorSpace, startHex: UInt32, endHex: UInt32) -> CGGradient? {
        let colors = [cgColor(hex: startHex), cgColor(hex: endHex)] as CFArray
        let locations: [CGFloat] = [0.0, 1.0]
        return CGGradient(colorsSpace: colorSpace, colors: colors, locations: locations)
    }

    private static func cgColor(hex: UInt32, alpha: CGFloat = 1.0) -> CGColor {
        let r = CGFloat((hex >> 16) & 0xFF) / 255.0
        let g = CGFloat((hex >> 8) & 0xFF) / 255.0
        let b = CGFloat(hex & 0xFF) / 255.0
        return CGColor(red: r, green: g, blue: b, alpha: alpha)
    }
}
