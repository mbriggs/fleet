// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "Fleet",
    platforms: [.macOS(.v26), .iOS("27.0")],
    products: [
        .library(name: "FleetKit", targets: ["FleetKit"]),
        .library(name: "FleetUI", targets: ["FleetUI"]),
    ],
    targets: [
        // Models, networking and rules, with no views.
        .target(name: "FleetKit"),
        // Views the Mac and iPhone apps share.
        .target(name: "FleetUI", dependencies: ["FleetKit"], resources: [.copy("Resources/archivo.woff2")]),
        .executableTarget(name: "FleetMac", dependencies: ["FleetKit", "FleetUI"]),
        .testTarget(name: "FleetKitTests", dependencies: ["FleetKit", "FleetUI"]),
    ]
)
