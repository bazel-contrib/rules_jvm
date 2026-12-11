package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import java.util.Objects;
import java.util.SortedMap;
import java.util.SortedSet;
import java.util.TreeMap;
import java.util.TreeSet;

class PerClassData {
  PerClassData() {
    this(new TreeSet<>(), new TreeMap<>(), new TreeMap<>());
  }

  @Override
  public String toString() {
    return "PerClassData{"
        + "annotations="
        + annotations
        + ", perMethodAnnotations="
        + perMethodAnnotations
        + ", perFieldAnnotations="
        + perFieldAnnotations
        + '}';
  }

  PerClassData(
      SortedSet<String> annotations,
      SortedMap<String, SortedSet<String>> perMethodAnnotations,
      SortedMap<String, SortedSet<String>> perFieldAnnotations) {
    this.annotations = annotations;
    this.perMethodAnnotations = perMethodAnnotations;
    this.perFieldAnnotations = perFieldAnnotations;
  }

  final SortedSet<String> annotations;

  final SortedMap<String, SortedSet<String>> perMethodAnnotations;
  final SortedMap<String, SortedSet<String>> perFieldAnnotations;

  void addAnnotation(String annotation) {
    annotations.add(annotation);
  }

  /** Methods are keyed by name, with {@code <init>} for constructors. */
  void addMethodAnnotation(String method, String annotation) {
    perMethodAnnotations.computeIfAbsent(method, unused -> new TreeSet<>()).add(annotation);
  }

  void addFieldAnnotation(String field, String annotation) {
    perFieldAnnotations.computeIfAbsent(field, unused -> new TreeSet<>()).add(annotation);
  }

  public void merge(PerClassData other) {
    annotations.addAll(other.annotations);
    other.perMethodAnnotations.forEach(
        (method, methodAnnotations) ->
            methodAnnotations.forEach(annotation -> addMethodAnnotation(method, annotation)));
    other.perFieldAnnotations.forEach(
        (field, fieldAnnotations) ->
            fieldAnnotations.forEach(annotation -> addFieldAnnotation(field, annotation)));
  }

  @Override
  public boolean equals(Object o) {
    if (this == o) return true;
    if (o == null || getClass() != o.getClass()) return false;
    PerClassData that = (PerClassData) o;
    return Objects.equals(annotations, that.annotations)
        && Objects.equals(perMethodAnnotations, that.perMethodAnnotations)
        && Objects.equals(perFieldAnnotations, that.perFieldAnnotations);
  }

  @Override
  public int hashCode() {
    return Objects.hash(annotations, perMethodAnnotations, perFieldAnnotations);
  }
}
