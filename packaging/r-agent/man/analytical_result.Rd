\name{analytical_result}
\alias{analytical_result}
\title{Build an analytical result with source provenance}
\usage{
analytical_result(value, unit, definition, source, source_captured_at,
                  synthetic = FALSE)
}
\arguments{
\item{value}{Metric value, or NULL when unavailable.}
\item{unit}{Unit of measurement.}
\item{definition}{Metric definition.}
\item{source}{Source reference.}
\item{source_captured_at}{Actual capture time as POSIXct, or NULL when unknown.}
\item{synthetic}{Whether the result represents synthetic data.}
}
\value{A named list suitable for a published analytical function.}
\description{Include metric meaning, source freshness, generation time and dashboard path.}
