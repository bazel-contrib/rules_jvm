package com.example;

import com.google.auto.value.AutoValue;

@AutoValue
abstract class Example {
  @AutoValue.Builder
  abstract static class Builder {
    abstract Example build();
  }
}
