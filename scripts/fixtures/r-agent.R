library(shinyhubagent)
registry <- analytics("R operations report")
registry$tool(function(period) {
  list(period = period, value = 148, unit = "ms", synthetic = TRUE)
}, "latency", "Illustrative latency for a period", list(period = "string"))
app <- registry$attach(shiny::shinyApp(shiny::fluidPage("Operations dashboard"),
                                       function(input, output) {}))
shiny::runApp(app, host = "127.0.0.1", port = as.integer(Sys.getenv("PORT")),
              launch.browser = FALSE)
