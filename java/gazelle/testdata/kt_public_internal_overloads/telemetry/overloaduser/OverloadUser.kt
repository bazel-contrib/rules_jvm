package example.overloaduser

import example.telemetry.createReporter
import example.telemetry.telemetry

fun useInternalOverload() = createReporter("telemetry", useDefaults = true)

fun useInternalExtension() = 1.telemetry()
