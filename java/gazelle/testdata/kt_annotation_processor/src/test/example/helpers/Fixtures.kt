package example.helpers

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class Fixture(val name: String)
