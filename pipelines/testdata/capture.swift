// A changing target lets the test distinguish live capture from blank or stale frames.
import AppKit

final class CaptureTarget: NSWindow {
    private var red = true

    @objc func changeColor(_ timer: Timer) {
        red.toggle()
        backgroundColor = red ? .red : .blue
        display()
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let screen = NSScreen.screens[0].frame
let window = CaptureTarget(
    contentRect: screen.insetBy(dx: screen.width / 4, dy: screen.height / 4),
    styleMask: .borderless, backing: .buffered, defer: false)
window.level = .floating
window.backgroundColor = .red
window.orderFrontRegardless()
window.display()
FileHandle.standardOutput.write(Data("ready\n".utf8))

Timer.scheduledTimer(timeInterval: 0.25, target: window,
                     selector: #selector(CaptureTarget.changeColor(_:)),
                     userInfo: nil, repeats: true)
app.run()
