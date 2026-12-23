#!/usr/bin/env swift
// Canonical TokBar Brand Icon, Tray Icon & Favicon Generator
// Matches the LiteChao "Bar Series" Tahoe Liquid Glass visual language (LiteBar / OtpBar):
// - Light: C-1 Glacier Liquid Glass + Sapphire Token Meter Capsule -> resources/icon.png
// - Dark:  Option 5 Obsidian Monochrome Layers + Alabaster Token Meter Capsule -> resources/icon-dark.png
// - Dock:  Compact 256x256 Light & Dark PNGs for runtime Dock.SetIcon -> resources/icon-dock-{light,dark}.png
// - Tray:  32x36 (@2x 16x18pt) frameless 3-bar pill template icon -> resources/tray-icon.png
// - Web:   site/icon.png, site/favicon.ico, site/og.png (1200x630),
//          site/assets/{app-icon-256,app-icon-dark-256,app-icon-128,app-icon-dark-128,
//          apple-touch-icon,favicon-64,favicon-32,favicon-16}.png, site/assets/favicon.svg

import AppKit
import CoreGraphics
import Foundation
import ImageIO

let scriptURL = URL(fileURLWithPath: CommandLine.arguments[0]).standardizedFileURL
let rootDir = scriptURL.deletingLastPathComponent().deletingLastPathComponent()
let resourcesDir = rootDir.appendingPathComponent("resources", isDirectory: true)
let siteDir = rootDir.appendingPathComponent("site", isDirectory: true)
let siteAssetsDir = siteDir.appendingPathComponent("assets", isDirectory: true)

try FileManager.default.createDirectory(at: resourcesDir, withIntermediateDirectories: true)
try FileManager.default.createDirectory(at: siteAssetsDir, withIntermediateDirectories: true)

let srgb = CGColorSpace(name: CGColorSpace.sRGB)!

func rgba(_ hex: UInt32, _ a: CGFloat = 1.0) -> CGColor {
    CGColor(
        srgbRed: CGFloat((hex >> 16) & 255) / 255.0,
        green: CGFloat((hex >> 8) & 255) / 255.0,
        blue: CGFloat(hex & 255) / 255.0,
        alpha: a
    )
}

/// Canonical Apple macOS continuous superellipse squircle (identical to LiteBar & OtpBar).
func squirclePath(_ rect: CGRect, radius rawRadius: CGFloat) -> CGPath {
    let r = min(rawRadius, min(rect.width, rect.height) * 0.5)
    let ext = min(r * 1.2819, min(rect.width, rect.height) * 0.5)
    let c1 = ext * 0.452
    let c2 = r * 0.148
    let minX = rect.minX, maxX = rect.maxX, minY = rect.minY, maxY = rect.maxY
    let p = CGMutablePath()
    p.move(to: CGPoint(x: minX + ext, y: minY))
    p.addLine(to: CGPoint(x: maxX - ext, y: minY))
    p.addCurve(to: CGPoint(x: maxX, y: minY + ext), control1: CGPoint(x: maxX - ext + c1, y: minY), control2: CGPoint(x: maxX, y: minY + c2))
    p.addLine(to: CGPoint(x: maxX, y: maxY - ext))
    p.addCurve(to: CGPoint(x: maxX - ext, y: maxY), control1: CGPoint(x: maxX, y: maxY - c2), control2: CGPoint(x: maxX - ext + c1, y: maxY))
    p.addLine(to: CGPoint(x: minX + ext, y: maxY))
    p.addCurve(to: CGPoint(x: minX, y: maxY - ext), control1: CGPoint(x: minX + ext - c1, y: maxY), control2: CGPoint(x: minX, y: maxY - c2))
    p.addLine(to: CGPoint(x: minX, y: minY + ext))
    p.addCurve(to: CGPoint(x: minX + ext, y: minY), control1: CGPoint(x: minX, y: minY + c2), control2: CGPoint(x: minX + ext - c1, y: minY))
    p.closeSubpath()
    return p
}

func pillPath(_ rect: CGRect) -> CGPath {
    let r = min(rect.width, rect.height) * 0.5
    return CGPath(roundedRect: rect, cornerWidth: r, cornerHeight: r, transform: nil)
}

func roundedRectPath(_ rect: CGRect, radius: CGFloat) -> CGPath {
    let r = min(radius, min(rect.width, rect.height) * 0.5)
    return CGPath(roundedRect: rect, cornerWidth: r, cornerHeight: r, transform: nil)
}

func makeCtx(width: Int, height: Int) -> CGContext {
    let info = CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.premultipliedFirst.rawValue
    let ctx = CGContext(
        data: nil,
        width: width,
        height: height,
        bitsPerComponent: 8,
        bytesPerRow: width * 4,
        space: srgb,
        bitmapInfo: info
    )!
    ctx.setAllowsAntialiasing(true)
    ctx.setShouldAntialias(true)
    ctx.interpolationQuality = .high
    ctx.translateBy(x: 0, y: CGFloat(height))
    ctx.scaleBy(x: 1, y: -1)
    return ctx
}

func makeCtx(_ size: Int = 1024) -> CGContext {
    makeCtx(width: size, height: size)
}

func fillLinear(_ ctx: CGContext, path: CGPath, colors: [CGColor], locs: [CGFloat], start: CGPoint, end: CGPoint) {
    ctx.saveGState()
    ctx.addPath(path)
    ctx.clip()
    let grad = CGGradient(colorsSpace: srgb, colors: colors as CFArray, locations: locs)!
    ctx.drawLinearGradient(grad, start: start, end: end, options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
    ctx.restoreGState()
}

func fillRadial(_ ctx: CGContext, clipPath: CGPath, colors: [CGColor], locs: [CGFloat], center: CGPoint, radius: CGFloat) {
    ctx.saveGState()
    ctx.addPath(clipPath)
    ctx.clip()
    let grad = CGGradient(colorsSpace: srgb, colors: colors as CFArray, locations: locs)!
    ctx.drawRadialGradient(grad, startCenter: center, startRadius: 0, endCenter: center, endRadius: radius, options: [.drawsAfterEndLocation])
    ctx.restoreGState()
}

func drawBaseSquircle(
    _ ctx: CGContext,
    topColor: UInt32,
    midColor: UInt32,
    botColor: UInt32,
    rimLight: CGColor,
    rimDark: CGColor,
    sheenAlpha: CGFloat,
    shadowColor: UInt32,
    shadowAlpha: CGFloat,
    rimWidth: CGFloat
) -> (CGRect, CGPath) {
    let box = CGRect(x: 100, y: 100, width: 824, height: 824)
    let path = squirclePath(box, radius: 185.4)

    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 22), blur: 44, color: rgba(shadowColor, shadowAlpha))
    ctx.addPath(path)
    ctx.setFillColor(rgba(midColor))
    ctx.fillPath()
    ctx.restoreGState()

    fillLinear(
        ctx, path: path,
        colors: [rgba(topColor), rgba(midColor), rgba(botColor)],
        locs: [0.0, 0.52, 1.0],
        start: CGPoint(x: 512, y: 100),
        end: CGPoint(x: 512, y: 924)
    )

    if sheenAlpha > 0 {
        ctx.saveGState()
        ctx.addPath(path)
        ctx.clip()
        let sheen = CGGradient(
            colorsSpace: srgb,
            colors: [rgba(0xFFFFFF, sheenAlpha), rgba(0xFFFFFF, 0.0)] as CFArray,
            locations: [0.0, 1.0]
        )!
        ctx.drawRadialGradient(
            sheen,
            startCenter: CGPoint(x: 512, y: 125),
            startRadius: 0,
            endCenter: CGPoint(x: 512, y: 260),
            endRadius: 550,
            options: []
        )
        ctx.restoreGState()
    }

    ctx.saveGState()
    ctx.addPath(path)
    ctx.clip()
    let halfRim = rimWidth * 0.5
    let insetPath = squirclePath(box.insetBy(dx: halfRim, dy: halfRim), radius: 185.4 - halfRim)
    ctx.addPath(insetPath)
    ctx.setLineWidth(rimWidth)
    ctx.replacePathWithStrokedPath()
    ctx.clip()
    let rimGrad = CGGradient(colorsSpace: srgb, colors: [rimLight, rimDark] as CFArray, locations: [0.0, 1.0])!
    ctx.drawLinearGradient(rimGrad, start: CGPoint(x: 512, y: 100), end: CGPoint(x: 512, y: 924), options: [])
    ctx.restoreGState()

    return (box, path)
}

/// Draws the minimalist etched 4x2 activity heatmap + quiet summary metric pills inside the middle crystal card.
func drawMiddleCardTelemetry(
    _ ctx: CGContext,
    inkHex: UInt32,
    centerY: CGFloat,
    leftX: CGFloat,
    rightX: CGFloat
) {
    // Left: 4x2 rounded contribution heatmap micro-grid
    let cell: CGFloat = 38
    let gap: CGFloat = 12
    let gridH = cell * 2 + gap
    let startY = centerY - gridH * 0.5

    let intensities: [[CGFloat]] = [
        [0.12, 0.26, 0.48, 0.78],
        [0.24, 0.44, 0.16, 0.46],
    ]
    for row in 0..<2 {
        for col in 0..<4 {
            let x = leftX + CGFloat(col) * (cell + gap)
            let y = startY + CGFloat(row) * (cell + gap)
            let p = roundedRectPath(CGRect(x: x, y: y, width: cell, height: cell), radius: 10)
            ctx.addPath(p)
            ctx.setFillColor(rgba(inkHex, intensities[row][col]))
            ctx.fillPath()
        }
    }

    // Right: quiet two-row summary bars aligned to grid top/bottom
    let barH: CGFloat = 24
    let topBarY = startY + 9
    let botBarY = startY + gridH - barH - 9
    let segGap: CGFloat = 12
    let rightSpan = rightX - (leftX + 4 * cell + 3 * gap + 42)
    let barStartX = rightX - rightSpan

    // Row 1: two-segment composition pill
    let seg1W = rightSpan * 0.62
    let seg2W = rightSpan - seg1W - segGap
    ctx.addPath(pillPath(CGRect(x: barStartX, y: topBarY, width: seg1W, height: barH)))
    ctx.setFillColor(rgba(inkHex, 0.19))
    ctx.fillPath()
    ctx.addPath(pillPath(CGRect(x: barStartX + seg1W + segGap, y: topBarY, width: seg2W, height: barH)))
    ctx.setFillColor(rgba(inkHex, 0.11))
    ctx.fillPath()

    // Row 2: quiet label bar + luminous status bead
    let dotD: CGFloat = 24
    let botBarW = rightSpan - dotD - segGap - 18
    ctx.addPath(pillPath(CGRect(x: barStartX, y: botBarY, width: botBarW, height: barH)))
    ctx.setFillColor(rgba(inkHex, 0.12))
    ctx.fillPath()
    ctx.addEllipse(in: CGRect(x: rightX - dotD, y: botBarY, width: dotD, height: dotD))
    ctx.setFillColor(rgba(inkHex, 0.78))
    ctx.fillPath()
}

/// Draws the TokBar hero motif inside the top capsule:
/// Left: 3 crisp pill-rounded vertical token bars (mid-tall-mid cadence, baseline-aligned).
/// Right: sleek horizontal stacked Tok-Bar progress gauge.
func drawHeroTokenMotif(
    _ ctx: CGContext,
    topRect: CGRect,
    primaryColor: CGColor,
    secondaryColor: CGColor,
    trackColor: CGColor,
    barShadowColor: CGColor?
) {
    let midY = topRect.midY
    let barW: CGFloat = 38
    let barGap: CGFloat = 20
    let barHeights: [CGFloat] = [56, 96, 74]
    let baselineY = midY + 48 // exact vertical center for 96px tallest bar (midY-48 .. midY+48)
    let barsStartX = topRect.minX + 74

    // Left: 3 crisp vertical pill bars
    ctx.saveGState()
    if let sh = barShadowColor {
        ctx.setShadow(offset: CGSize(width: 0, height: 4), blur: 10, color: sh)
    }
    for (idx, h) in barHeights.enumerated() {
        let x = barsStartX + CGFloat(idx) * (barW + barGap)
        let r = CGRect(x: x, y: baselineY - h, width: barW, height: h)
        ctx.addPath(pillPath(r))
        ctx.setFillColor(primaryColor)
        ctx.fillPath()
    }
    ctx.restoreGState()

    // Right: sleek horizontal stacked Tok-Bar gauge (36px tall so every segment reads unmistakably as a meter bar)
    let gaugeH: CGFloat = 36
    let gaugeX = barsStartX + 3 * barW + 2 * barGap + 52
    let gaugeW = (topRect.maxX - 74) - gaugeX
    let gaugeY = midY - gaugeH * 0.5
    let trackRect = CGRect(x: gaugeX, y: gaugeY, width: gaugeW, height: gaugeH)

    // Frosted gauge track
    ctx.addPath(pillPath(trackRect))
    ctx.setFillColor(trackColor)
    ctx.fillPath()

    // Active primary token fill segment + elongated secondary cache-hit segment
    let seg1W = round(gaugeW * 0.55)
    let segGap: CGFloat = 10
    let seg2W = round(gaugeW * 0.25)

    ctx.saveGState()
    if let sh = barShadowColor {
        ctx.setShadow(offset: CGSize(width: 0, height: 3), blur: 8, color: sh)
    }
    ctx.addPath(pillPath(CGRect(x: gaugeX, y: gaugeY, width: seg1W, height: gaugeH)))
    ctx.setFillColor(primaryColor)
    ctx.fillPath()
    ctx.restoreGState()

    // Secondary cache-hit segment
    ctx.addPath(pillPath(CGRect(x: gaugeX + seg1W + segGap, y: gaugeY, width: seg2W, height: gaugeH)))
    ctx.setFillColor(secondaryColor)
    ctx.fillPath()
}

/// Light Mode: C-1 Glacial Tahoe Liquid Glass + Layered Telemetry Cards + Sapphire Token Meter Capsule
func renderLightIcon() -> CGImage {
    let ctx = makeCtx(1024)
    let (_, basePath) = drawBaseSquircle(
        ctx,
        topColor: 0xF4F8FF,
        midColor: 0xDCEBFF,
        botColor: 0xBDD8FF,
        rimLight: rgba(0xFFFFFF, 0.96),
        rimDark: rgba(0x3B82F6, 0.22),
        sheenAlpha: 0.22,
        shadowColor: 0x060B18,
        shadowAlpha: 0.20,
        rimWidth: 5.0
    )

    // Atmospheric glacial radial lighting matching LiteBar & OtpBar
    fillRadial(
        ctx, clipPath: basePath,
        colors: [rgba(0x60A5FA, 0.42), rgba(0x93C5FD, 0.12), rgba(0xFFFFFF, 0.0)],
        locs: [0, 0.55, 1],
        center: CGPoint(x: 680, y: 740),
        radius: 440
    )
    fillRadial(
        ctx, clipPath: basePath,
        colors: [rgba(0xFFFFFF, 0.85), rgba(0xFFFFFF, 0.0)],
        locs: [0, 1],
        center: CGPoint(x: 310, y: 240),
        radius: 460
    )

    let midRect = CGRect(x: 232, y: 404, width: 560, height: 280)
    let midPath = squirclePath(midRect, radius: 68)

    // Back frosted glass depth card (cleanly clipped outside midRect via even-odd)
    let backRect = CGRect(x: 278, y: 506, width: 468, height: 268)
    let backPath = squirclePath(backRect, radius: 64)
    ctx.saveGState()
    let cutOut = CGMutablePath()
    cutOut.addRect(CGRect(x: 0, y: 0, width: 1024, height: 1024))
    cutOut.addPath(midPath)
    ctx.addPath(cutOut)
    ctx.clip(using: .evenOdd)
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 24), blur: 46, color: rgba(0x1E3A8A, 0.20))
    fillLinear(
        ctx, path: backPath,
        colors: [rgba(0xFFFFFF, 0.78), rgba(0xDBEAFE, 0.72)],
        locs: [0, 1],
        start: CGPoint(x: 512, y: 506),
        end: CGPoint(x: 512, y: 774)
    )
    ctx.restoreGState()
    ctx.addPath(backPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.92))
    ctx.setLineWidth(4.0)
    ctx.strokePath()
    ctx.restoreGState()

    // Middle translucent crystal card
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 22), blur: 42, color: rgba(0x1E3A8A, 0.22))
    fillLinear(
        ctx, path: midPath,
        colors: [rgba(0xFFFFFF, 0.97), rgba(0xEFF6FF, 0.92)],
        locs: [0, 1],
        start: CGPoint(x: 512, y: 404),
        end: CGPoint(x: 512, y: 684)
    )
    ctx.restoreGState()
    ctx.saveGState()
    ctx.addPath(midPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.98))
    ctx.setLineWidth(4.5)
    ctx.strokePath()
    ctx.restoreGState()

    // Etched activity heatmap + quiet summary metric pills inside middle card
    drawMiddleCardTelemetry(ctx, inkHex: 0x2563EB, centerY: 558, leftX: 298, rightX: 726)

    // Top Hero Sapphire Liquid-Glass Token Capsule
    let topRect = CGRect(x: 204, y: 262, width: 616, height: 168)
    let topPath = pillPath(topRect)
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 24), blur: 46, color: rgba(0x1E40AF, 0.28))
    fillLinear(
        ctx, path: topPath,
        colors: [rgba(0x3B82F6), rgba(0x2563EB), rgba(0x1D4ED8)],
        locs: [0, 0.52, 1],
        start: CGPoint(x: 512, y: 262),
        end: CGPoint(x: 512, y: 430)
    )
    ctx.restoreGState()

    // Internal liquid-glass specular sheen + rim highlight on hero pill
    fillRadial(
        ctx, clipPath: topPath,
        colors: [rgba(0xFFFFFF, 0.44), rgba(0xFFFFFF, 0.0)],
        locs: [0, 1],
        center: CGPoint(x: 380, y: 270),
        radius: 280
    )
    ctx.saveGState()
    ctx.addPath(topPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.44))
    ctx.setLineWidth(3.5)
    ctx.strokePath()
    ctx.restoreGState()

    drawHeroTokenMotif(
        ctx,
        topRect: topRect,
        primaryColor: rgba(0xFFFFFF, 0.98),
        secondaryColor: rgba(0xFFFFFF, 0.52),
        trackColor: rgba(0xFFFFFF, 0.24),
        barShadowColor: rgba(0x0F172A, 0.14)
    )

    return ctx.makeImage()!
}

/// Dark Mode: Option 5 Obsidian Monochrome Liquid Glass + Smoked Cards + Pure Alabaster Token Capsule
func renderDarkIcon() -> CGImage {
    let ctx = makeCtx(1024)
    let (_, basePath) = drawBaseSquircle(
        ctx,
        topColor: 0x2A2D34,
        midColor: 0x1A1C21,
        botColor: 0x0E1014,
        rimLight: rgba(0xFFFFFF, 0.24),
        rimDark: rgba(0xFFFFFF, 0.04),
        sheenAlpha: 0.14,
        shadowColor: 0x000000,
        shadowAlpha: 0.36,
        rimWidth: 4.4
    )

    fillRadial(
        ctx, clipPath: basePath,
        colors: [rgba(0xFFFFFF, 0.09), rgba(0xFFFFFF, 0.0)],
        locs: [0, 1],
        center: CGPoint(x: 512, y: 310),
        radius: 420
    )

    let midRect = CGRect(x: 240, y: 408, width: 544, height: 274)
    let midPath = squirclePath(midRect, radius: 62)

    // Back smoked-glass card (cleanly clipped outside midRect)
    let backRect = CGRect(x: 286, y: 514, width: 452, height: 254)
    let backPath = squirclePath(backRect, radius: 58)
    ctx.saveGState()
    let cutOut = CGMutablePath()
    cutOut.addRect(CGRect(x: 0, y: 0, width: 1024, height: 1024))
    cutOut.addPath(midPath)
    ctx.addPath(cutOut)
    ctx.clip(using: .evenOdd)
    fillLinear(
        ctx, path: backPath,
        colors: [rgba(0xFFFFFF, 0.10), rgba(0xFFFFFF, 0.045)],
        locs: [0, 1],
        start: CGPoint(x: 512, y: 514),
        end: CGPoint(x: 512, y: 768)
    )
    ctx.addPath(backPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.15))
    ctx.setLineWidth(3.0)
    ctx.strokePath()
    ctx.restoreGState()

    // Middle smoked-glass card
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 18), blur: 36, color: rgba(0x000000, 0.42))
    fillLinear(
        ctx, path: midPath,
        colors: [rgba(0xFFFFFF, 0.19), rgba(0xFFFFFF, 0.085)],
        locs: [0, 1],
        start: CGPoint(x: 512, y: 408),
        end: CGPoint(x: 512, y: 682)
    )
    ctx.restoreGState()
    ctx.saveGState()
    ctx.addPath(midPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.24))
    ctx.setLineWidth(3.5)
    ctx.strokePath()
    ctx.restoreGState()

    drawMiddleCardTelemetry(ctx, inkHex: 0xFFFFFF, centerY: 558, leftX: 304, rightX: 720)

    // Top Hero Alabaster-White Token Capsule
    let topRect = CGRect(x: 204, y: 264, width: 616, height: 164)
    let topPath = pillPath(topRect)
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 22), blur: 44, color: rgba(0x000000, 0.48))
    fillLinear(
        ctx, path: topPath,
        colors: [rgba(0xFFFFFF), rgba(0xECEEF2)],
        locs: [0, 1],
        start: CGPoint(x: 512, y: 264),
        end: CGPoint(x: 512, y: 428)
    )
    ctx.restoreGState()

    drawHeroTokenMotif(
        ctx,
        topRect: topRect,
        primaryColor: rgba(0x111318, 0.90),
        secondaryColor: rgba(0x111318, 0.36),
        trackColor: rgba(0x111318, 0.13),
        barShadowColor: nil
    )

    return ctx.makeImage()!
}

/// Bar-Series Menu Bar Template Icon (Option 2 — Frameless Minimal 3-Bar Pill):
/// 32x36px (@2x of 16x18pt) monochrome black-on-transparent PNG with 3 crisp bottom-aligned
/// pill-rounded vertical bars (mid-tall-mid matching the App Icon's 3-bar token motif).
func renderTrayIcon() -> CGImage {
    let ctx = makeCtx(width: 32, height: 36)
    ctx.scaleBy(x: 2.0, y: 2.0) // draw in logical pt (16x18pt); every 0.5pt = 1 exact Retina pixel

    let black = rgba(0x000000, 1.0)

    // 3 pixel-snapped vertical pill bars (width=3.0pt / 6px, gap=2.0pt / 4px, r=1.5pt / 3px),
    // optically centered in 16x18pt (3px horizontal margin, 6px top/bottom vertical margin).
    // Exact integer Retina px bounds: x=[3..9, 13..19, 23..29], y=[17..30, 6..30, 12..30]
    let barW: CGFloat = 3.0
    let baselineY: CGFloat = 15.0
    let bars: [(x: CGFloat, h: CGFloat)] = [
        (1.5, 6.5),
        (6.5, 12.0),
        (11.5, 9.0),
    ]
    ctx.setFillColor(black)
    for bar in bars {
        let r = CGRect(x: bar.x, y: baselineY - bar.h, width: barW, height: bar.h)
        ctx.addPath(pillPath(r))
        ctx.fillPath()
    }

    return ctx.makeImage()!
}

func pngData(from image: CGImage) -> Data {
    let data = NSMutableData()
    let dest = CGImageDestinationCreateWithData(data, "public.png" as CFString, 1, nil)!
    CGImageDestinationAddImage(dest, image, nil)
    CGImageDestinationFinalize(dest)
    return data as Data
}

func resize(_ image: CGImage, to px: Int, cropInset: CGFloat = 0) -> CGImage {
    let info = CGBitmapInfo.byteOrder32Little.rawValue | CGImageAlphaInfo.premultipliedFirst.rawValue
    let ctx = CGContext(data: nil, width: px, height: px, bitsPerComponent: 8, bytesPerRow: px * 4, space: srgb, bitmapInfo: info)!
    ctx.setAllowsAntialiasing(true)
    ctx.setShouldAntialias(true)
    ctx.interpolationQuality = .high
    let source: CGImage
    if cropInset > 0, let cropped = image.cropping(to: CGRect(
        x: cropInset,
        y: cropInset,
        width: CGFloat(image.width) - cropInset * 2,
        height: CGFloat(image.height) - cropInset * 2
    )) {
        source = cropped
    } else {
        source = image
    }
    ctx.draw(source, in: CGRect(x: 0, y: 0, width: px, height: px))
    return ctx.makeImage()!
}

func buildICO(entries: [(size: Int, png: Data)]) -> Data {
    var out = Data()
    func appendLE16(_ v: UInt16) {
        var le = v.littleEndian
        out.append(Data(bytes: &le, count: 2))
    }
    func appendLE32(_ v: UInt32) {
        var le = v.littleEndian
        out.append(Data(bytes: &le, count: 4))
    }
    appendLE16(0) // reserved
    appendLE16(1) // ICO type
    appendLE16(UInt16(entries.count))
    var offset = UInt32(6 + 16 * entries.count)
    for e in entries {
        out.append(UInt8(e.size >= 256 ? 0 : e.size))
        out.append(UInt8(e.size >= 256 ? 0 : e.size))
        out.append(0)
        out.append(0)
        appendLE16(1)
        appendLE16(32)
        appendLE32(UInt32(e.png.count))
        appendLE32(offset)
        offset += UInt32(e.png.count)
    }
    for e in entries {
        out.append(e.png)
    }
    return out
}

/// Renders the canonical 1200x630 Bar-Series Glacier Liquid Glass social share card (site/og.png).
func renderOGCover(lightIcon: CGImage) -> CGImage {
    let W = 1200
    let H = 630
    let rep = NSBitmapImageRep(
        bitmapDataPlanes: nil,
        pixelsWide: W,
        pixelsHigh: H,
        bitsPerSample: 8,
        samplesPerPixel: 4,
        hasAlpha: true,
        isPlanar: false,
        colorSpaceName: .deviceRGB,
        bytesPerRow: 0,
        bitsPerPixel: 0
    )!
    rep.size = NSSize(width: W, height: H)

    NSGraphicsContext.saveGraphicsState()
    let nsCtx = NSGraphicsContext(bitmapImageRep: rep)!
    NSGraphicsContext.current = nsCtx
    nsCtx.imageInterpolation = .high
    let ctx = nsCtx.cgContext

    // Work in top-down coordinates (0,0 top-left) for crisp layout math
    ctx.saveGState()
    ctx.translateBy(x: 0, y: CGFloat(H))
    ctx.scaleBy(x: 1, y: -1)

    let fullRect = CGRect(x: 0, y: 0, width: W, height: H)
    let fullPath = CGPath(rect: fullRect, transform: nil)

    // 1. Glacier Liquid Glass sky background
    fillLinear(
        ctx, path: fullPath,
        colors: [rgba(0xF8FBFF), rgba(0xEEF5FF), rgba(0xDCEBFF)],
        locs: [0.0, 0.52, 1.0],
        start: CGPoint(x: 0, y: 0),
        end: CGPoint(x: CGFloat(W), y: CGFloat(H))
    )

    // Atmospheric Sapphire & Studio White radial lighting
    fillRadial(
        ctx, clipPath: fullPath,
        colors: [rgba(0x3B82F6, 0.24), rgba(0x60A5FA, 0.08), rgba(0xFFFFFF, 0.0)],
        locs: [0.0, 0.52, 1.0],
        center: CGPoint(x: 930, y: 315),
        radius: 490
    )
    fillRadial(
        ctx, clipPath: fullPath,
        colors: [rgba(0xFFFFFF, 0.90), rgba(0xFFFFFF, 0.0)],
        locs: [0.0, 1.0],
        center: CGPoint(x: 210, y: 120),
        radius: 460
    )
    fillRadial(
        ctx, clipPath: fullPath,
        colors: [rgba(0x93C5FD, 0.20), rgba(0xFFFFFF, 0.0)],
        locs: [0.0, 1.0],
        center: CGPoint(x: 180, y: 580),
        radius: 380
    )

    // Subtle Swiss architectural dot grid in background
    ctx.setFillColor(rgba(0x1E3A8A, 0.055))
    var gx: CGFloat = 36
    while gx < CGFloat(W) {
        var gy: CGFloat = 36
        while gy < CGFloat(H) {
            ctx.fillEllipse(in: CGRect(x: gx - 1.0, y: gy - 1.0, width: 2.0, height: 2.0))
            gy += 36
        }
        gx += 36
    }

    // Helper to measure & draw top-down text cleanly via NSAttributedString (left or right aligned)
    func measureText(_ str: String, font: NSFont, kern: CGFloat = 0) -> CGSize {
        (str as NSString).size(withAttributes: [.font: font, .kern: kern as NSNumber])
    }

    func drawText(
        _ str: String,
        at origin: CGPoint,
        font: NSFont,
        colorHex: UInt32,
        alpha: CGFloat = 1.0,
        kern: CGFloat = 0
    ) -> CGSize {
        let col = NSColor(
            srgbRed: CGFloat((colorHex >> 16) & 255) / 255.0,
            green: CGFloat((colorHex >> 8) & 255) / 255.0,
            blue: CGFloat(colorHex & 255) / 255.0,
            alpha: alpha
        )
        let attrs: [NSAttributedString.Key: Any] = [
            .font: font,
            .foregroundColor: col,
            .kern: kern as NSNumber,
        ]
        let ns = str as NSString
        let sz = ns.size(withAttributes: attrs)
        ctx.saveGState()
        // Flip back to AppKit's bottom-up space for NSString drawing
        ctx.translateBy(x: 0, y: CGFloat(H))
        ctx.scaleBy(x: 1, y: -1)
        let appKitY = CGFloat(H) - origin.y - sz.height
        ns.draw(at: NSPoint(x: origin.x, y: appKitY), withAttributes: attrs)
        ctx.restoreGState()
        return sz
    }

    func drawTextRight(
        _ str: String,
        rightX: CGFloat,
        y: CGFloat,
        font: NSFont,
        colorHex: UInt32,
        alpha: CGFloat = 1.0,
        kern: CGFloat = 0
    ) -> CGSize {
        let sz = measureText(str, font: font, kern: kern)
        return drawText(str, at: CGPoint(x: rightX - sz.width, y: y), font: font, colorHex: colorHex, alpha: alpha, kern: kern)
    }

    // Helper for drawing a CGImage upright in our top-down context
    func drawCGImageUpright(_ image: CGImage, in rect: CGRect) {
        ctx.saveGState()
        ctx.translateBy(x: rect.minX, y: rect.maxY)
        ctx.scaleBy(x: 1, y: -1)
        ctx.draw(image, in: CGRect(x: 0, y: 0, width: rect.width, height: rect.height))
        ctx.restoreGState()
    }

    // 2. Left Editorial Column (vertically balanced with right stage card y=66..564)
    let leftX: CGFloat = 74

    // Eyebrow capsule: Bar Series · macOS
    let eyebrowFont = NSFont.systemFont(ofSize: 15, weight: .semibold)
    let eyebrowText = "Bar Series  ·  macOS Menu Bar"
    let eyebrowTextSz = measureText(eyebrowText, font: eyebrowFont)
    let eyebrowRect = CGRect(x: leftX, y: 94, width: eyebrowTextSz.width + 46, height: 34)
    let eyebrowPath = pillPath(eyebrowRect)
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 6), blur: 16, color: rgba(0x1E3A8A, 0.08))
    ctx.addPath(eyebrowPath)
    ctx.setFillColor(rgba(0xFFFFFF, 0.88))
    ctx.fillPath()
    ctx.restoreGState()
    ctx.addPath(eyebrowPath)
    ctx.setStrokeColor(rgba(0x2563EB, 0.16))
    ctx.setLineWidth(1.2)
    ctx.strokePath()
    // Sapphire pulse dot
    ctx.setFillColor(rgba(0x2563EB, 0.22))
    ctx.fillEllipse(in: CGRect(x: eyebrowRect.minX + 12, y: eyebrowRect.midY - 7, width: 14, height: 14))
    ctx.setFillColor(rgba(0x2563EB, 1.0))
    ctx.fillEllipse(in: CGRect(x: eyebrowRect.minX + 15, y: eyebrowRect.midY - 4, width: 8, height: 8))
    _ = drawText(
        eyebrowText,
        at: CGPoint(x: eyebrowRect.minX + 33, y: eyebrowRect.midY - eyebrowTextSz.height * 0.5 - 0.5),
        font: eyebrowFont,
        colorHex: 0x1D4ED8,
        kern: -0.1
    )

    // Brand Icon + "TokBar" Title Lockup
    let iconSize: CGFloat = 96
    let iconRect = CGRect(x: leftX - 8, y: 152, width: iconSize, height: iconSize)
    drawCGImageUpright(lightIcon, in: iconRect)

    let titleFont = NSFont.systemFont(ofSize: 66, weight: .bold)
    let titleSz = measureText("TokBar", font: titleFont, kern: -2.0)
    _ = drawText(
        "TokBar",
        at: CGPoint(x: leftX + iconSize + 4, y: iconRect.midY - titleSz.height * 0.5 - 2),
        font: titleFont,
        colorHex: 0x0C1728,
        kern: -2.0
    )

    // Headline + Subtitle
    _ = drawText(
        "macOS AI Token Monitor",
        at: CGPoint(x: leftX, y: 272),
        font: NSFont.systemFont(ofSize: 36, weight: .semibold),
        colorHex: 0x0C1728,
        kern: -0.9
    )
    _ = drawText(
        "Track 15 AI coding agents & search past chats with ⌘K.",
        at: CGPoint(x: leftX, y: 326),
        font: NSFont.systemFont(ofSize: 20, weight: .regular),
        colorHex: 0x3B4C66,
        kern: -0.2
    )

    // Feature micro-pills
    let chips = ["Pure Go", "Liquid Glass", "Zero WebView", "Apple Notarized"]
    let chipFont = NSFont.systemFont(ofSize: 14, weight: .medium)
    var chipX = leftX
    let chipY: CGFloat = 382
    let chipH: CGFloat = 32
    for chip in chips {
        let sz = measureText(chip, font: chipFont)
        let r = CGRect(x: chipX, y: chipY, width: sz.width + 26, height: chipH)
        let p = pillPath(r)
        ctx.addPath(p)
        ctx.setFillColor(rgba(0x2563EB, 0.085))
        ctx.fillPath()
        ctx.addPath(p)
        ctx.setStrokeColor(rgba(0x2563EB, 0.16))
        ctx.setLineWidth(1.0)
        ctx.strokePath()
        _ = drawText(
            chip,
            at: CGPoint(x: r.minX + 13, y: r.midY - sz.height * 0.5 - 0.5),
            font: chipFont,
            colorHex: 0x1E40AF,
            kern: -0.1
        )
        chipX = r.maxX + 10
    }

    // Bottom Domain & Platform Pills (matching LiteBar's OG cover anchor)
    let pillY: CGFloat = 482
    let pillH: CGFloat = 48

    let domainStr = "tokbar.litechao.com"
    let domainFont = NSFont.systemFont(ofSize: 18, weight: .semibold)
    let domainSz = (domainStr as NSString).size(withAttributes: [.font: domainFont, .kern: -0.2 as NSNumber])
    let domainRect = CGRect(x: leftX, y: pillY, width: domainSz.width + 40, height: pillH)
    let domainPath = pillPath(domainRect)
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 10), blur: 24, color: rgba(0x1D4ED8, 0.28))
    fillLinear(
        ctx, path: domainPath,
        colors: [rgba(0x3B82F6), rgba(0x2563EB), rgba(0x1D4ED8)],
        locs: [0.0, 0.52, 1.0],
        start: CGPoint(x: domainRect.midX, y: domainRect.minY),
        end: CGPoint(x: domainRect.midX, y: domainRect.maxY)
    )
    ctx.restoreGState()
    _ = drawText(
        domainStr,
        at: CGPoint(x: domainRect.minX + 20, y: domainRect.midY - domainSz.height * 0.5 - 0.5),
        font: domainFont,
        colorHex: 0xFFFFFF,
        kern: -0.2
    )

    let metaStr = "macOS 13–27 · Universal"
    let metaFont = NSFont.systemFont(ofSize: 16.5, weight: .medium)
    let metaSz = (metaStr as NSString).size(withAttributes: [.font: metaFont, .kern: -0.1 as NSNumber])
    let metaRect = CGRect(x: domainRect.maxX + 14, y: pillY, width: metaSz.width + 36, height: pillH)
    let metaPath = pillPath(metaRect)
    ctx.addPath(metaPath)
    ctx.setFillColor(rgba(0xFFFFFF, 0.84))
    ctx.fillPath()
    ctx.addPath(metaPath)
    ctx.setStrokeColor(rgba(0x0C1728, 0.09))
    ctx.setLineWidth(1.2)
    ctx.strokePath()
    _ = drawText(
        metaStr,
        at: CGPoint(x: metaRect.minX + 18, y: metaRect.midY - metaSz.height * 0.5 - 0.5),
        font: metaFont,
        colorHex: 0x24344D,
        kern: -0.1
    )

    // 3. Right Stage: Crisp Synthetic Liquid Glass TokBar Popover Preview Card
    let cardRect = CGRect(x: 696, y: 66, width: 434, height: 498)
    let cardPath = squirclePath(cardRect, radius: 28)

    // Back stacked glass halo card (subtle depth echo of Bar-series icon)
    let backCardRect = CGRect(x: 724, y: 88, width: 422, height: 486)
    let backCardPath = squirclePath(backCardRect, radius: 28)
    ctx.saveGState()
    let cutOut = CGMutablePath()
    cutOut.addRect(fullRect)
    cutOut.addPath(cardPath)
    ctx.addPath(cutOut)
    ctx.clip(using: .evenOdd)
    fillLinear(
        ctx, path: backCardPath,
        colors: [rgba(0xFFFFFF, 0.55), rgba(0xDBEAFE, 0.45)],
        locs: [0, 1],
        start: CGPoint(x: backCardRect.midX, y: backCardRect.minY),
        end: CGPoint(x: backCardRect.midX, y: backCardRect.maxY)
    )
    ctx.addPath(backCardPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.82))
    ctx.setLineWidth(1.5)
    ctx.strokePath()
    ctx.restoreGState()

    // Main frosted Liquid Glass card
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: 22), blur: 52, color: rgba(0x1E3A8A, 0.18))
    fillLinear(
        ctx, path: cardPath,
        colors: [rgba(0xFFFFFF, 0.88), rgba(0xF4F8FF, 0.78)],
        locs: [0, 1],
        start: CGPoint(x: cardRect.midX, y: cardRect.minY),
        end: CGPoint(x: cardRect.midX, y: cardRect.maxY)
    )
    ctx.restoreGState()
    ctx.addPath(cardPath)
    ctx.setStrokeColor(rgba(0xFFFFFF, 0.96))
    ctx.setLineWidth(2.0)
    ctx.strokePath()
    ctx.addPath(squirclePath(cardRect.insetBy(dx: 1, dy: 1), radius: 27))
    ctx.setStrokeColor(rgba(0x1E3A8A, 0.08))
    ctx.setLineWidth(1.0)
    ctx.strokePath()

    let cx = cardRect.minX + 20
    let cw = cardRect.width - 40

    // Card Header: mini Bar-Series icon + "TokBar" + [⌘K Search] pill
    drawCGImageUpright(lightIcon, in: CGRect(x: cx - 2, y: cardRect.minY + 16, width: 28, height: 28))
    _ = drawText(
        "TokBar",
        at: CGPoint(x: cx + 31, y: cardRect.minY + 21),
        font: NSFont.systemFont(ofSize: 15, weight: .semibold),
        colorHex: 0x0C1728,
        kern: -0.3
    )
    let searchPill = CGRect(x: cardRect.maxX - 134, y: cardRect.minY + 17, width: 114, height: 26)
    ctx.addPath(pillPath(searchPill))
    ctx.setFillColor(rgba(0x0C1728, 0.055))
    ctx.fillPath()
    _ = drawText(
        "⌘K  Search",
        at: CGPoint(x: searchPill.minX + 18, y: searchPill.minY + 5.5),
        font: NSFont.systemFont(ofSize: 12, weight: .medium),
        colorHex: 0x475569
    )

    // Source strip
    let srcY = cardRect.minY + 54
    let allPill = CGRect(x: cx, y: srcY, width: 42, height: 22)
    ctx.addPath(pillPath(allPill))
    ctx.setFillColor(rgba(0xFFFFFF, 0.95))
    ctx.fillPath()
    ctx.addPath(pillPath(allPill))
    ctx.setStrokeColor(rgba(0x0C1728, 0.07))
    ctx.setLineWidth(0.8)
    ctx.strokePath()
    _ = drawText("All", at: CGPoint(x: allPill.minX + 13, y: srcY + 4), font: NSFont.systemFont(ofSize: 11.5, weight: .semibold), colorHex: 0x0C1728)

    let sources: [(name: String, col: UInt32)] = [
        ("Codex", 0x10B981),
        ("Claude", 0xF59E0B),
        ("Cursor", 0x6366F1),
        ("Agy", 0xE06324),
        ("+11", 0x64748B),
    ]
    var sx = allPill.maxX + 10
    for src in sources {
        if src.name != "+11" {
            ctx.setFillColor(rgba(src.col, 1.0))
            ctx.fillEllipse(in: CGRect(x: sx, y: srcY + 8, width: 6, height: 6))
            sx += 10
        }
        let sz = drawText(src.name, at: CGPoint(x: sx, y: srcY + 4), font: NSFont.systemFont(ofSize: 11.5, weight: .medium), colorHex: 0x475569)
        sx += sz.width + 12
    }

    // Inner Hero Telemetry Plate
    let heroPlate = CGRect(x: cx, y: cardRect.minY + 88, width: cw, height: 108)
    let heroPlatePath = roundedRectPath(heroPlate, radius: 16)
    ctx.addPath(heroPlatePath)
    ctx.setFillColor(rgba(0xFFFFFF, 0.80))
    ctx.fillPath()
    ctx.addPath(heroPlatePath)
    ctx.setStrokeColor(rgba(0x0C1728, 0.06))
    ctx.setLineWidth(1.0)
    ctx.strokePath()

    _ = drawText("TOTAL TOKENS", at: CGPoint(x: heroPlate.minX + 16, y: heroPlate.minY + 13), font: NSFont.systemFont(ofSize: 10.5, weight: .semibold), colorHex: 0x64748B, kern: 0.6)
    _ = drawText("48.6M", at: CGPoint(x: heroPlate.minX + 16, y: heroPlate.minY + 29), font: NSFont.monospacedDigitSystemFont(ofSize: 30, weight: .bold), colorHex: 0x0C1728, kern: -0.8)
    _ = drawTextRight("Cache Hit 94.8%  ·  15 Agents", rightX: heroPlate.maxX - 16, y: heroPlate.minY + 45, font: NSFont.systemFont(ofSize: 11.5, weight: .medium), colorHex: 0x475569)

    // Stacked Composition Bar
    let compRect = CGRect(x: heroPlate.minX + 16, y: heroPlate.minY + 76, width: heroPlate.width - 32, height: 8)
    ctx.addPath(pillPath(compRect))
    ctx.setFillColor(rgba(0x0C1728, 0.06))
    ctx.fillPath()
    ctx.saveGState()
    ctx.addPath(pillPath(compRect))
    ctx.clip()
    let segs: [(frac: CGFloat, hex: UInt32)] = [(0.62, 0x2563EB), (0.21, 0x38BDF8), (0.10, 0x10B981), (0.07, 0xF59E0B)]
    var segX = compRect.minX
    for seg in segs {
        let w = compRect.width * seg.frac
        ctx.setFillColor(rgba(seg.hex, 1.0))
        ctx.fill(CGRect(x: segX, y: compRect.minY, width: max(0, w - 2), height: compRect.height))
        segX += w
    }
    ctx.restoreGState()

    // Inner Activity Heatmap Plate (exact interior padding top/bottom/left/right)
    let heatPlate = CGRect(x: cx, y: heroPlate.maxY + 12, width: cw, height: 162)
    let heatPlatePath = roundedRectPath(heatPlate, radius: 16)
    ctx.addPath(heatPlatePath)
    ctx.setFillColor(rgba(0xFFFFFF, 0.80))
    ctx.fillPath()
    ctx.addPath(heatPlatePath)
    ctx.setStrokeColor(rgba(0x0C1728, 0.06))
    ctx.setLineWidth(1.0)
    ctx.strokePath()

    _ = drawText("ACTIVITY HEATMAP", at: CGPoint(x: heatPlate.minX + 16, y: heatPlate.minY + 13), font: NSFont.systemFont(ofSize: 10.5, weight: .semibold), colorHex: 0x64748B, kern: 0.6)
    _ = drawTextRight("Last 15 Weeks", rightX: heatPlate.maxX - 16, y: heatPlate.minY + 12.5, font: NSFont.systemFont(ofSize: 11, weight: .medium), colorHex: 0x64748B)

    // 15 x 5 Sapphire heatmap grid (15*18 + 14*6.5 = 361px == heatPlate.width - 32 exact fit; 5*18 + 4*6 = 114px height, 14px bottom padding)
    let cols = 15
    let rows = 5
    let cellS: CGFloat = 18.0
    let cellGapX: CGFloat = 6.5
    let cellGapY: CGFloat = 6.0
    let gridW = CGFloat(cols) * cellS + CGFloat(cols - 1) * cellGapX
    let gridStartX = heatPlate.midX - gridW * 0.5
    let gridStartY = heatPlate.minY + 34
    let ramp: [CGColor] = [
        rgba(0x0C1728, 0.055),
        rgba(0xDBEAFE, 1.0),
        rgba(0x93C5FD, 1.0),
        rgba(0x3B82F6, 1.0),
        rgba(0x1D4ED8, 1.0),
    ]
    let heatPattern: [[Int]] = [
        [0, 1, 2, 1, 0, 2, 3, 2, 1, 3, 4, 3, 2, 4, 3],
        [1, 2, 3, 2, 1, 3, 4, 3, 2, 4, 4, 3, 4, 3, 4],
        [0, 1, 2, 3, 2, 2, 3, 4, 3, 2, 3, 4, 3, 4, 3],
        [1, 0, 1, 2, 1, 3, 2, 3, 4, 3, 2, 3, 4, 2, 4],
        [0, 1, 1, 0, 2, 1, 2, 2, 3, 2, 4, 3, 2, 3, 2],
    ]
    for r in 0..<rows {
        for c in 0..<cols {
            let x = gridStartX + CGFloat(c) * (cellS + cellGapX)
            let y = gridStartY + CGFloat(r) * (cellS + cellGapY)
            let p = roundedRectPath(CGRect(x: x, y: y, width: cellS, height: cellS), radius: 5)
            ctx.addPath(p)
            ctx.setFillColor(ramp[heatPattern[r][c]])
            ctx.fillPath()
        }
    }

    // Bottom Models Usage Plate
    let modPlate = CGRect(x: cx, y: heatPlate.maxY + 12, width: cw, height: 104)
    let modPlatePath = roundedRectPath(modPlate, radius: 16)
    ctx.addPath(modPlatePath)
    ctx.setFillColor(rgba(0xFFFFFF, 0.80))
    ctx.fillPath()
    ctx.addPath(modPlatePath)
    ctx.setStrokeColor(rgba(0x0C1728, 0.06))
    ctx.setLineWidth(1.0)
    ctx.strokePath()

    let modelRows: [(name: String, share: String, frac: CGFloat, col: UInt32)] = [
        ("Codex", "42%", 0.82, 0x10B981),
        ("Claude Code", "31%", 0.60, 0x2563EB),
        ("Antigravity", "19%", 0.38, 0xE06324),
    ]
    for (idx, row) in modelRows.enumerated() {
        let ry = modPlate.minY + 15 + CGFloat(idx) * 29
        ctx.setFillColor(rgba(row.col, 1.0))
        ctx.fillEllipse(in: CGRect(x: modPlate.minX + 16, y: ry + 4.5, width: 6.5, height: 6.5))
        _ = drawText(row.name, at: CGPoint(x: modPlate.minX + 29, y: ry), font: NSFont.systemFont(ofSize: 12, weight: .medium), colorHex: 0x0C1728)
        _ = drawTextRight(row.share, rightX: modPlate.maxX - 16, y: ry, font: NSFont.monospacedDigitSystemFont(ofSize: 11.5, weight: .semibold), colorHex: 0x475569)

        let track = CGRect(x: modPlate.minX + 124, y: ry + 5.5, width: modPlate.width - 178, height: 5)
        ctx.addPath(pillPath(track))
        ctx.setFillColor(rgba(0x0C1728, 0.06))
        ctx.fillPath()
        ctx.addPath(pillPath(CGRect(x: track.minX, y: track.minY, width: track.width * row.frac, height: track.height)))
        ctx.setFillColor(rgba(row.col, 0.90))
        ctx.fillPath()
    }

    ctx.restoreGState()
    NSGraphicsContext.restoreGraphicsState()

    return rep.cgImage!
}

// 1. Render master 1024x1024 Light (C-1) & Dark (Option 5) app icons
let lightMaster = renderLightIcon()
let darkMaster = renderDarkIcon()
let lightMasterPNG = pngData(from: lightMaster)
let darkMasterPNG = pngData(from: darkMaster)

try lightMasterPNG.write(to: resourcesDir.appendingPathComponent("icon.png"))
try darkMasterPNG.write(to: resourcesDir.appendingPathComponent("icon-dark.png"))
try lightMasterPNG.write(to: siteDir.appendingPathComponent("icon.png"))

// 2. Compact 256x256 Dock icons (full macOS squircle margins intact) for lightweight //go:embed
let dockLightPNG = pngData(from: resize(lightMaster, to: 256))
let dockDarkPNG = pngData(from: resize(darkMaster, to: 256))
try dockLightPNG.write(to: resourcesDir.appendingPathComponent("icon-dock-light.png"))
try dockDarkPNG.write(to: resourcesDir.appendingPathComponent("icon-dock-dark.png"))

// 3. Retina @2x Menu Bar Template Icon (32x36px)
let trayPNG = pngData(from: renderTrayIcon())
try trayPNG.write(to: resourcesDir.appendingPathComponent("tray-icon.png"))

// 4. Web icons (256px uncropped matching OtpBar site + 128px tight-cropped matching LiteBar navbar)
try dockLightPNG.write(to: siteAssetsDir.appendingPathComponent("app-icon-256.png"))
try dockDarkPNG.write(to: siteAssetsDir.appendingPathComponent("app-icon-dark-256.png"))
try pngData(from: resize(lightMaster, to: 128, cropInset: 72)).write(to: siteAssetsDir.appendingPathComponent("app-icon-128.png"))
try pngData(from: resize(darkMaster, to: 128, cropInset: 72)).write(to: siteAssetsDir.appendingPathComponent("app-icon-dark-128.png"))

// 5. Apple Touch Icon (180x180) & crisp favicons (64, 32, 16, .ico)
try pngData(from: resize(lightMaster, to: 180, cropInset: 88)).write(to: siteAssetsDir.appendingPathComponent("apple-touch-icon.png"))
let fav64Data = pngData(from: resize(lightMaster, to: 64, cropInset: 88))
let fav32Data = pngData(from: resize(lightMaster, to: 32, cropInset: 88))
let fav16Data = pngData(from: resize(lightMaster, to: 16, cropInset: 88))
try fav64Data.write(to: siteAssetsDir.appendingPathComponent("favicon-64.png"))
try fav32Data.write(to: siteAssetsDir.appendingPathComponent("favicon-32.png"))
try fav16Data.write(to: siteAssetsDir.appendingPathComponent("favicon-16.png"))
try buildICO(entries: [(16, fav16Data), (32, fav32Data)]).write(to: siteDir.appendingPathComponent("favicon.ico"))

// 6. Adaptive Light/Dark SVG Favicon (simplified for razor-sharp 16-32px legibility)
let faviconSVG = """
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" fill="none">
  <defs>
    <linearGradient id="bg-l" x1="32" y1="2" x2="32" y2="62" gradientUnits="userSpaceOnUse">
      <stop offset="0" stop-color="#F4F8FF"/>
      <stop offset="0.55" stop-color="#DCEBFF"/>
      <stop offset="1" stop-color="#BDD8FF"/>
    </linearGradient>
    <linearGradient id="pill-l" x1="32" y1="15" x2="32" y2="29" gradientUnits="userSpaceOnUse">
      <stop offset="0" stop-color="#3B82F6"/>
      <stop offset="0.52" stop-color="#2563EB"/>
      <stop offset="1" stop-color="#1D4ED8"/>
    </linearGradient>
    <linearGradient id="bg-d" x1="32" y1="2" x2="32" y2="62" gradientUnits="userSpaceOnUse">
      <stop offset="0" stop-color="#2A2D34"/>
      <stop offset="0.55" stop-color="#1A1C21"/>
      <stop offset="1" stop-color="#0E1014"/>
    </linearGradient>
  </defs>
  <style>
    .dark-v { display: none; }
    @media (prefers-color-scheme: dark) {
      .light-v { display: none; }
      .dark-v { display: inline; }
    }
  </style>
  <g class="light-v">
    <rect x="2" y="2" width="60" height="60" rx="14" fill="url(#bg-l)" stroke="#FFFFFF" stroke-opacity="0.92" stroke-width="1.5"/>
    <rect x="15" y="34" width="34" height="19" rx="5.5" fill="#FFFFFF" fill-opacity="0.72" stroke="#FFFFFF" stroke-opacity="0.9" stroke-width="1"/>
    <rect x="11" y="26" width="42" height="20" rx="6" fill="#FFFFFF" fill-opacity="0.94" stroke="#FFFFFF" stroke-width="1.2"/>
    <rect x="17" y="34" width="4" height="4" rx="1.2" fill="#2563EB" fill-opacity="0.24"/>
    <rect x="22.5" y="34" width="4" height="4" rx="1.2" fill="#2563EB" fill-opacity="0.48"/>
    <rect x="28" y="34" width="4" height="4" rx="1.2" fill="#2563EB" fill-opacity="0.80"/>
    <rect x="36" y="34.5" width="11" height="3" rx="1.5" fill="#2563EB" fill-opacity="0.18"/>
    <rect x="9" y="15" width="46" height="14" rx="7" fill="url(#pill-l)"/>
    <rect x="14.5" y="21.2" width="3.2" height="5.0" rx="1.6" fill="#FFFFFF"/>
    <rect x="19.5" y="17.8" width="3.2" height="8.4" rx="1.6" fill="#FFFFFF"/>
    <rect x="24.5" y="19.8" width="3.2" height="6.4" rx="1.6" fill="#FFFFFF"/>
    <rect x="31.5" y="19.8" width="18" height="4.4" rx="2.2" fill="#FFFFFF" fill-opacity="0.28"/>
    <rect x="31.5" y="19.8" width="11.5" height="4.4" rx="2.2" fill="#FFFFFF"/>
  </g>
  <g class="dark-v">
    <rect x="2" y="2" width="60" height="60" rx="14" fill="url(#bg-d)" stroke="#FFFFFF" stroke-opacity="0.22" stroke-width="1.5"/>
    <rect x="15" y="34" width="34" height="19" rx="5.5" fill="#FFFFFF" fill-opacity="0.10" stroke="#FFFFFF" stroke-opacity="0.16" stroke-width="1"/>
    <rect x="11" y="26" width="42" height="20" rx="6" fill="#FFFFFF" fill-opacity="0.18" stroke="#FFFFFF" stroke-opacity="0.26" stroke-width="1.2"/>
    <rect x="17" y="34" width="4" height="4" rx="1.2" fill="#FFFFFF" fill-opacity="0.22"/>
    <rect x="22.5" y="34" width="4" height="4" rx="1.2" fill="#FFFFFF" fill-opacity="0.46"/>
    <rect x="28" y="34" width="4" height="4" rx="1.2" fill="#FFFFFF" fill-opacity="0.80"/>
    <rect x="36" y="34.5" width="11" height="3" rx="1.5" fill="#FFFFFF" fill-opacity="0.20"/>
    <rect x="9" y="15" width="46" height="14" rx="7" fill="#F4F6FA"/>
    <rect x="14.5" y="21.2" width="3.2" height="5.0" rx="1.6" fill="#111318" fill-opacity="0.90"/>
    <rect x="19.5" y="17.8" width="3.2" height="8.4" rx="1.6" fill="#111318" fill-opacity="0.90"/>
    <rect x="24.5" y="19.8" width="3.2" height="6.4" rx="1.6" fill="#111318" fill-opacity="0.90"/>
    <rect x="31.5" y="19.8" width="18" height="4.4" rx="2.2" fill="#111318" fill-opacity="0.16"/>
    <rect x="31.5" y="19.8" width="11.5" height="4.4" rx="2.2" fill="#111318" fill-opacity="0.88"/>
  </g>
</svg>
"""
try faviconSVG.write(to: siteAssetsDir.appendingPathComponent("favicon.svg"), atomically: true, encoding: .utf8)

// 7. Social OG Cover (1200x630 Bar-Series Glacier Liquid Glass card)
let ogPNG = pngData(from: renderOGCover(lightIcon: lightMaster))
try ogPNG.write(to: siteDir.appendingPathComponent("og.png"))

print("Generated canonical TokBar Bar-Series brand icons, Dock icons, tray icon, web favicons, and site/og.png successfully.")
