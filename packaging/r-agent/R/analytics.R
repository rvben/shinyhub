#' Register and publish app-wide analytical functions
#'
#' Create a registry, register explicitly named read-only functions that take
#' no arguments or named scalar arguments, and attach it to a shinyApp.
#' Functions must enforce any finer-grained data permissions themselves.
#'
#' @param name Display name of the MCP server.
#' @return A list with tool and attach functions.
#' @export
analytics <- function(name = "Shiny analytics") {
  tools <- new.env(parent = emptyenv())
  attached <- FALSE

  tool <- function(fun, name, description, arguments = list()) {
    if (attached) stop("Register tools before attaching")
    if (!is.function(fun) || length(name) != 1L ||
        !grepl("^[a-z][a-z0-9_]{0,63}$", name) ||
        exists(name, tools, inherits = FALSE)) stop("Invalid or duplicate tool")
    if (length(description) != 1L || !nzchar(description) ||
        nchar(description) > 500L) stop("Invalid description")
    if (!is.list(arguments) || length(arguments) != length(names(arguments)) ||
        anyDuplicated(names(arguments)) || "..." %in% names(formals(fun)) ||
        !identical(sort(names(formals(fun))), sort(names(arguments))) ||
        !all(unlist(arguments, use.names = FALSE) %in% c("string", "number", "integer", "boolean"))) {
      stop("Declare every named scalar argument")
    }
    props <- lapply(arguments, function(type) list(type = type))
    if (!length(props)) props <- structure(list(), names = character())
    schema <- list(type = "object", properties = props,
                   required = unname(as.list(names(arguments))),
                   additionalProperties = FALSE)
    tools[[name]] <- list(fun = fun, arguments = arguments,
      descriptor = list(name = name, description = description, inputSchema = schema,
                        annotations = list(readOnlyHint = TRUE, destructiveHint = FALSE,
                                           idempotentHint = TRUE, openWorldHint = FALSE)))
    invisible(fun)
  }

  json <- function(value) jsonlite::toJSON(value, auto_unbox = TRUE, null = "null", na = "null")
  response <- function(value, status = 200L) {
    shiny::httpResponse(status, "application/json", json(value),
                        headers = list("Cache-Control" = "no-store"))
  }
  rpc_error <- function(id, code, message) {
    response(list(jsonrpc = "2.0", id = id, error = list(code = code, message = message)))
  }
  result <- function(id, value) response(list(jsonrpc = "2.0", id = id, result = value))
  tool_error <- function(id, message) result(id, list(isError = TRUE,
    content = list(list(type = "text", text = message))))

  handle <- function(req) {
    if (!identical(req$REQUEST_METHOD, "POST")) {
      return(shiny::httpResponse(405L, headers = list(Allow = "POST")))
    }
    if (!is.null(req$HTTP_ORIGIN)) return(shiny::httpResponse(403L))
    if (is.null(req$CONTENT_TYPE) || !grepl("^application/json($|;)", req$CONTENT_TYPE)) {
      return(shiny::httpResponse(415L))
    }
    bytes <- req$rook.input$read(16385L)
    if (length(bytes) > 16384L) return(shiny::httpResponse(413L))
    if (is.raw(bytes)) bytes <- rawToChar(bytes)
    if (nchar(bytes, type = "bytes") > 16384L) return(shiny::httpResponse(413L))
    msg <- tryCatch(jsonlite::fromJSON(bytes, simplifyVector = FALSE),
                    error = function(e) NULL)
    if (!is.list(msg) || !identical(msg$jsonrpc, "2.0") ||
        !is.character(msg$method) || length(msg$method) != 1L) {
      return(rpc_error(NULL, -32600L, "Invalid request"))
    }
    id <- msg$id
    if (is.null(id)) return(shiny::httpResponse(202L))
    if (identical(msg$method, "initialize")) {
      return(result(id, list(protocolVersion = "2025-06-18",
        capabilities = list(tools = structure(list(), names = character())),
        serverInfo = list(name = name, version = "0.1.0"))))
    }
    if (identical(msg$method, "ping")) return(result(id, structure(list(), names = character())))
    if (identical(msg$method, "tools/list")) {
      return(result(id, list(tools = lapply(ls(tools), function(n) tools[[n]]$descriptor))))
    }
    if (!identical(msg$method, "tools/call")) return(rpc_error(id, -32601L, "Method not found"))
    params <- msg$params
    if (!is.list(params) || !is.character(params$name) ||
        length(params$name) != 1L || !exists(params$name, tools, inherits = FALSE)) {
      return(tool_error(id, "Unknown analytical tool"))
    }
    selected <- tools[[params$name]]
    args <- params$arguments
    if (is.null(args)) args <- list()
    if (!is.list(args) || anyDuplicated(names(args)) ||
        length(args) != length(selected$arguments) ||
        !identical(sort(names(args)), sort(names(selected$arguments)))) {
      return(tool_error(id, "Invalid arguments"))
    }
    valid <- function(x, type) {
      if (length(x) != 1L || is.list(x) || is.null(x)) return(FALSE)
      switch(type, string = is.character(x), boolean = is.logical(x) && !is.na(x),
             number = is.numeric(x) && is.finite(x),
             integer = is.numeric(x) && is.finite(x) && x == trunc(x), FALSE)
    }
    for (arg in names(args)) {
      if (!valid(args[[arg]], selected$arguments[[arg]])) {
        return(tool_error(id, "Invalid argument type"))
      }
    }
    outcome <- tryCatch({
      value <- do.call(selected$fun, args)
      if (!is.list(value) || is.null(names(value)) || anyDuplicated(names(value))) {
        stop("Expected a structured object")
      }
      encoded <- json(value)
      if (nchar(encoded, type = "bytes") > 32768L) stop("Result too large")
      list(content = list(list(type = "text", text = as.character(encoded))),
           structuredContent = value, isError = FALSE)
    }, error = function(e) NULL)
    if (is.null(outcome)) return(tool_error(id, "Analytical tool failed"))
    result(id, outcome)
  }

  attach <- function(app) {
    if (attached || !inherits(app, "shiny.appobj")) stop("Expected an unattached Shiny app")
    original <- app$httpHandler
    app$httpHandler <- function(req) {
      if (identical(req$PATH_INFO, "/mcp")) return(handle(req))
      original(req)
    }
    attached <<- TRUE
    app
  }
  manifest_settings <- function() {
    names <- sort(ls(tools))
    descriptions <- setNames(lapply(names, function(n) tools[[n]]$descriptor$description), names)
    list(mcp = TRUE, mcp_tools = names, mcp_tool_descriptions = descriptions)
  }
  list(tool = tool, attach = attach, manifest_settings = manifest_settings)
}

#' Build an analytical result with source provenance
#'
#' @param value Metric value, or NULL when unavailable.
#' @param unit Unit of measurement.
#' @param definition Metric definition.
#' @param source Source reference.
#' @param source_captured_at Actual capture time as POSIXct, or NULL when unknown.
#' @param synthetic Whether the result represents synthetic data.
#' @return A named list suitable for a published analytical function.
#' @export
analytical_result <- function(value, unit, definition, source, source_captured_at,
                              synthetic = FALSE) {
  valid_text <- function(x) is.character(x) && length(x) == 1L &&
    !is.na(x) && nzchar(trimws(x))
  if (!all(vapply(list(unit, definition, source), valid_text, logical(1)))) {
    stop("Unit, definition and source must be nonempty")
  }
  utc <- function(x) format(x, "%Y-%m-%dT%H:%M:%SZ", tz = "UTC")
  if (!is.null(source_captured_at) &&
      (!inherits(source_captured_at, "POSIXct") ||
       length(source_captured_at) != 1L || !is.finite(as.numeric(source_captured_at)))) {
    stop("Source capture time must be POSIXct or NULL")
  }
  slug <- Sys.getenv("SHINYHUB_APP_SLUG", unset = NA_character_)
  list(value = value, unit = unit, definition = definition, source = source,
       source_captured_at = if (is.null(source_captured_at)) NULL else utc(source_captured_at),
       generated_at = utc(Sys.time()),
       dashboard_path = if (is.na(slug) || !nzchar(slug)) NULL else paste0("/app/", slug, "/"),
       synthetic = synthetic)
}
