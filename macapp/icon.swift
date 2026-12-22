// Draws the app icon into an .iconset folder: swift icon.swift <out.iconset>
import AppKit

let out = CommandLine.arguments[1]
try FileManager.default.createDirectory(atPath: out, withIntermediateDirectories: true)

func draw(_ px: Int) -> Data {
    let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: px, pixelsHigh: px, bitsPerSample: 8,
                               samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                               colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
    let t = NSAffineTransform()
    t.scale(by: CGFloat(px) / 1024)
    t.concat()

    let dark = NSColor(red: 0.06, green: 0.08, blue: 0.13, alpha: 1)
    let tile = NSBezierPath(roundedRect: NSRect(x: 100, y: 100, width: 824, height: 824), xRadius: 185, yRadius: 185)
    NSGradient(starting: NSColor(red: 0.16, green: 0.21, blue: 0.34, alpha: 1), ending: dark)!.draw(in: tile, angle: -90)

    let hex = NSBezierPath()
    for i in 0..<6 {
        let a = CGFloat(i) * .pi / 3 + .pi / 2
        let p = NSPoint(x: 512 + 290 * cos(a), y: 512 + 290 * sin(a))
        i == 0 ? hex.move(to: p) : hex.line(to: p)
    }
    hex.close()
    NSGradient(starting: NSColor(red: 1, green: 0.80, blue: 0.25, alpha: 1),
               ending: NSColor(red: 0.96, green: 0.56, blue: 0.07, alpha: 1))!.draw(in: hex, angle: -90)

    let base = NSFont.systemFont(ofSize: 222, weight: .black)
    let font = base.fontDescriptor.withDesign(.rounded).flatMap { NSFont(descriptor: $0, size: 222) } ?? base
    let label = NSAttributedString(string: "k3s", attributes: [.font: font, .foregroundColor: dark, .kern: -6])
    // Center the drawn letters, not the line box.
    let line = CTLineCreateWithAttributedString(label)
    let box = CTLineGetBoundsWithOptions(line, .useGlyphPathBounds)
    let cg = NSGraphicsContext.current!.cgContext
    cg.textPosition = CGPoint(x: 512 - box.midX, y: 512 - box.midY)
    CTLineDraw(line, cg)

    NSGraphicsContext.restoreGraphicsState()
    return rep.representation(using: .png, properties: [:])!
}

for s in [16, 32, 128, 256, 512] {
    try draw(s).write(to: URL(fileURLWithPath: "\(out)/icon_\(s)x\(s).png"))
    try draw(s * 2).write(to: URL(fileURLWithPath: "\(out)/icon_\(s)x\(s)@2x.png"))
}
