library(shinyhubagent)
registry <- analytics("R operations report")
registry$tool(function(period) {
  c(list(period = period), analytical_result(148, "ms", "Illustrative latency",
    "Fixture", NULL, synthetic = TRUE))
}, "latency", "Illustrative latency for a period", list(period = "string"))
stopifnot(identical(registry$manifest_settings(),
                    list(mcp = TRUE, mcp_tools = "latency",
                         mcp_tool_descriptions = list(latency = "Illustrative latency for a period"))))
app <- registry$attach(shiny::shinyApp(shiny::fluidPage("Operations dashboard"),
                                       function(input, output) {}))
shiny::runApp(app, host = "127.0.0.1", port = as.integer(Sys.getenv("PORT")),
              launch.browser = FALSE)
