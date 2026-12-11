package com.example.bar

// Same package as Bar: with associates it shares Bar's Kotlin module and can read `internal`.
class BarTest {
  fun checksSecret() {
    check(Bar().secret() == 7)
  }
}
