package workspace.com.gazelle.kotlin.javaparser.generators

import com.example.AbstractModule

object ExampleModuleFactory {
  fun Config.buildModule(): AbstractModule =
    object : AbstractModule() {
      val objectProperty: com.example.ObjectPropertyDependency? = null
      var mutableObjectProperty: com.example.MutableObjectPropertyDependency? = null
      val delegatedObjectProperty: com.example.DelegatedObjectPropertyDependency by lazy {
        throw UnsupportedOperationException()
      }

      override fun configure() {
        val dependency: com.example.ConfigureDependency? = null
      }

      fun Registry.install() {
        val dependency: com.example.InstallDependency? = null
      }

      private fun Registry.installPrivate() {
        val dependency: com.example.PrivateInstallDependency? = null
      }
    }
}
