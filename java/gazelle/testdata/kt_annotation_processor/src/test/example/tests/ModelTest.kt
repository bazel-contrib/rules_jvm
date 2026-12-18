package example.tests

import com.squareup.moshi.JsonClass
import org.junit.Test

class ModelTest {
  @Test
  @JsonClass(generateAdapter = true)
  fun works() {}
}
