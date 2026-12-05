document.addEventListener("DOMContentLoaded", function () {
  var button = document.getElementById("try-agent-tool");
  var result = document.getElementById("agent-tool-result");
  button.addEventListener("click", async function () {
    button.disabled = true;
    result.textContent = "Waiting for the Shiny session...";
    try {
      var report = await window.shinyhubAgentTools.invoke("get_dashboard_state", {});
      var above = Object.values(report.checks).filter(function (check) {
        return check.status === "above_target";
      }).length;
      var unavailable = Object.values(report.checks).filter(function (check) {
        return check.status === "unavailable";
      }).length;
      result.textContent = report.period + ": " + above +
        " target checks above maximum, " + unavailable + " unavailable. No changes made.";
    } catch (error) {
      result.textContent = "Could not read the report: " + error.message;
    } finally {
      button.disabled = false;
    }
  });
});
