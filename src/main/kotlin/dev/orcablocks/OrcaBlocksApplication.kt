package dev.orcablocks

import org.springframework.boot.autoconfigure.SpringBootApplication
import org.springframework.boot.runApplication

@SpringBootApplication
class OrcaBlocksApplication

fun main(args: Array<String>) {
    runApplication<OrcaBlocksApplication>(*args)
}
