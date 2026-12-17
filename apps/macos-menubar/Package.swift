// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "XTwinMenuBar",
    platforms: [
        .macOS(.v13),
    ],
    products: [
        .library(
            name: "XTwinMenuBarCore",
            targets: ["XTwinMenuBarCore"]
        ),
        .executable(
            name: "XTwinMenuBar",
            targets: ["XTwinMenuBar"]
        ),
    ],
    targets: [
        .target(
            name: "XTwinMenuBarCore",
            path: "Sources/XTwinMenuBarCore"
        ),
        .executableTarget(
            name: "XTwinMenuBar",
            dependencies: ["XTwinMenuBarCore"],
            path: "Sources/XTwinMenuBar"
        ),
        .testTarget(
            name: "XTwinMenuBarTests",
            dependencies: ["XTwinMenuBarCore"],
            path: "Tests/XTwinMenuBarTests"
        ),
    ]
)
