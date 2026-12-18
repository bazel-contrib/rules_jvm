package example.pkg

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class Model(val name: String)
