package example.app

import example.telemetry.createReporter
import example.telemetry.telemetry

fun start() = createReporter("app")

fun startExtension() = "app".telemetry()
