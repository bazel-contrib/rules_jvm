package com.example.bar

class Bar {
  // An internal member that a same-module (associated) test may read.
  internal fun secret(): Int = 7
}
