package com.example.generics

import com.external.Result as TResult
import com.squareup.wire.Message

abstract class MessageSource<TMessage : Message<*, *>> {
  abstract fun toMessage(): TMessage
}

fun <TResult : ExternalBound> identity(value: TResult): TResult = value

typealias Items<TItem> = List<TItem>

val <TReceiver : ExternalReceiver> TReceiver.identity: TReceiver
  get() = this

fun localTypes() {
  class Local<TLocal>(val value: TLocal)
}

private class Private<TPrivate>(val value: TPrivate)

inline fun <reified TReified> type() = TReified::class

class Nested<TOuter : ExternalBound> {
  fun <TInner : TOuter> member(value: TInner): TOuter {
    fun <TOuter : NestedBound> local(value: TOuter): TOuter = value
    val outer: TOuter = value
    return outer
  }

  val after: TOuter? = null
}
