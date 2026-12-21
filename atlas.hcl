// Versioned migrations are the source of truth for database deployment.
env "local" {
  url = "maria://yukimiru:local-db-password@localhost:3306/yukimiru"
  dev = "docker://maria/11.4/dev"
  migration {
    dir = "file://migrations"
  }
}
