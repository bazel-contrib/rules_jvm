package com.example.generics

import com.external.TExported

class Scoped<TScoped, TExported>(val value: TScoped, val exported: TExported)

fun outside(value: TScoped): TScoped = value

fun exported(value: TExported): TExported = value
