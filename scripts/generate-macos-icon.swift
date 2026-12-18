#!/usr/bin/env swift
import AppKit
import CoreGraphics
import Foundation

// Generates apps/macos-menubar/Resources/AppIcon.icns from the official XTwin logo-icon.svg geometry.

func cgColor(hex: UInt32, alpha: CGFloat = 1.0) -> CGColor {
    let r = CGFloat((hex >> 16) & 0xFF) / 255.0
    let g = CGFloat((hex >> 8) & 0xFF) / 255.0
    let b = CGFloat(hex & 0xFF) / 255.0
    return CGColor(red: r, green: g, blue: b, alpha: alpha)
}

func makeLinearGradient(colorSpace: CGColorSpace, startHex: UInt32, endHex: UInt32) -> CGGradient? {
    let colors = [cgColor(hex: startHex), cgColor(hex: endHex)] as CFArray
    let locations: [CGFloat] = [0.0, 1.0]
    return CGGradient(colorsSpace: colorSpace, colors: colors, locations: locations)
}

func drawGradientStroke(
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

func renderIconPNG(pixelSize: Int, to url: URL) throws {
    let colorSpace = CGColorSpaceCreateDeviceRGB()
    let bitmapInfo = CGImageAlphaInfo.premultipliedLast.rawValue
    guard let ctx = CGContext(
        data: nil,
        width: pixelSize,
        height: pixelSize,
        bitsPerComponent: 8,
        bytesPerRow: 0,
        space: colorSpace,
        bitmapInfo: bitmapInfo
    ) else {
        throw NSError(domain: "XTwinIconGen", code: 1, userInfo: [NSLocalizedDescriptionKey: "Failed to create CGContext"])
    }

    let dim = CGFloat(pixelSize)
    ctx.translateBy(x: 0, y: dim)
    ctx.scaleBy(x: 1, y: -1)

    let rect = CGRect(x: 0, y: 0, width: dim, height: dim)
    let inset = dim * 0.08
    let target = rect.insetBy(dx: inset, dy: inset)
    let scale = min(target.width, target.height) / 128.0
    let ox = target.minX
    let oy = target.minY

    func pt(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
        CGPoint(x: ox + x * scale, y: oy + y * scale)
    }

    let tileRect = CGRect(x: ox + 4.0 * scale, y: oy + 4.0 * scale, width: 120.0 * scale, height: 120.0 * scale)
    let cornerRadius = 28.0 * scale
    let tilePath = CGPath(roundedRect: tileRect, cornerWidth: cornerRadius, cornerHeight: cornerRadius, transform: nil)

    ctx.saveGState()
    ctx.addPath(tilePath)
    ctx.clip()
    if let tileGrad = makeLinearGradient(colorSpace: colorSpace, startHex: 0x131B2E, endHex: 0x0D1322) {
        ctx.drawLinearGradient(tileGrad, start: pt(16, 8), end: pt(112, 120), options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
    }
    ctx.restoreGState()

    ctx.saveGState()
    ctx.addPath(tilePath)
    ctx.setStrokeColor(cgColor(hex: 0x2B3954))
    ctx.setLineWidth(2.0 * scale)
    ctx.strokePath()
    ctx.restoreGState()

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

    guard let cgImage = ctx.makeImage() else {
        throw NSError(domain: "XTwinIconGen", code: 2, userInfo: [NSLocalizedDescriptionKey: "Failed to make CGImage"])
    }
    let rep = NSBitmapImageRep(cgImage: cgImage)
    rep.size = NSSize(width: pixelSize, height: pixelSize)
    guard let pngData = rep.representation(using: .png, properties: [:]) else {
        throw NSError(domain: "XTwinIconGen", code: 3, userInfo: [NSLocalizedDescriptionKey: "Failed to encode PNG"])
    }
    try pngData.write(to: url)
}

let scriptURL = URL(fileURLWithPath: CommandLine.arguments[0]).standardizedFileURL
let repoRoot = scriptURL.deletingLastPathComponent().deletingLastPathComponent()
let outputICNS = repoRoot
    .appendingPathComponent("apps/macos-menubar/Resources/AppIcon.icns")

let fm = FileManager.default
try fm.createDirectory(at: outputICNS.deletingLastPathComponent(), withIntermediateDirectories: true)

let tempDir = fm.temporaryDirectory.appendingPathComponent("xtwin-iconset-\(UUID().uuidString)")
let iconsetDir = tempDir.appendingPathComponent("AppIcon.iconset")
try fm.createDirectory(at: iconsetDir, withIntermediateDirectories: true)
defer { try? fm.removeItem(at: tempDir) }

let specs: [(String, Int)] = [
    ("icon_16x16.png", 16),
    ("icon_16x16@2x.png", 32),
    ("icon_32x32.png", 32),
    ("icon_32x32@2x.png", 64),
    ("icon_128x128.png", 128),
    ("icon_128x128@2x.png", 256),
    ("icon_256x256.png", 256),
    ("icon_256x256@2x.png", 512),
    ("icon_512x512.png", 512),
    ("icon_512x512@2x.png", 1024),
]

for (filename, px) in specs {
    try renderIconPNG(pixelSize: px, to: iconsetDir.appendingPathComponent(filename))
}

let proc = Process()
proc.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
proc.arguments = ["-c", "icns", iconsetDir.path, "-o", outputICNS.path]
try proc.run()
proc.waitUntilExit()
if proc.terminationStatus != 0 {
    exit(proc.terminationStatus)
}
print("Generated \(outputICNS.path)")
