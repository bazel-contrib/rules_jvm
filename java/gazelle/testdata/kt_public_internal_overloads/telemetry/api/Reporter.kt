package example.telemetry

class Reporter

fun createReporter(name: String? = null): Reporter =
  createReporter(name, useDefaults = false)

internal fun createReporter(
  name: String?,
  useDefaults: Boolean,
): Reporter = Reporter()

fun String.telemetry(): Reporter = createReporter(this)

internal fun Int.telemetry(): Reporter = createReporter(toString())

internal fun internalOnly(): Reporter = Reporter()
