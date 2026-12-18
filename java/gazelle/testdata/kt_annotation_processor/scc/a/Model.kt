package example.scc.a

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class Model(val name: String)
