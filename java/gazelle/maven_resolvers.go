package gazelle

import (
	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
)

// mavenInstall is the Maven lock file, and optional index, a package resolves
// against.
type mavenInstall struct {
	installFile string
	indexFile   string
}

func mavenInstallOf(pc *javaconfig.Config) mavenInstall {
	return mavenInstall{installFile: pc.MavenInstallFile(), indexFile: pc.MavenIndexFile()}
}

// ensureMavenResolver creates the resolver for install unless one exists. The
// first install uses mavenResolver, which a test may already have set.
func (l *javaLang) ensureMavenResolver(install mavenInstall) {
	if l.firstMavenInstall == nil {
		l.firstMavenInstall = &install
		if l.mavenResolver == nil {
			l.mavenResolver = l.newMavenResolver(install)
		}
		return
	}
	if install == *l.firstMavenInstall {
		return
	}
	if _, ok := l.mavenResolvers[install]; ok {
		return
	}
	if l.mavenResolvers == nil {
		l.mavenResolvers = make(map[mavenInstall]maven.Resolver)
	}
	l.mavenResolvers[install] = l.newMavenResolver(install)
}

func (l *javaLang) newMavenResolver(install mavenInstall) maven.Resolver {
	resolver, err := maven.NewResolver(
		maven.WithInstallFile(install.installFile),
		maven.WithIndexFile(install.indexFile),
		maven.WithLogger(l.logger),
	)
	if err != nil {
		l.logger.Fatal().Err(err).Msgf("error creating Maven resolver for %s", install.installFile)
	}
	return resolver
}

// mavenResolverFor returns the resolver for pc's Maven install, or the first
// install's when pc is nil or names no other.
func (l *javaLang) mavenResolverFor(pc *javaconfig.Config) maven.Resolver {
	if pc != nil {
		if r, ok := l.mavenResolvers[mavenInstallOf(pc)]; ok {
			return r
		}
	}
	return l.mavenResolver
}
