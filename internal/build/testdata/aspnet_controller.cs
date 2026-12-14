[ApiController]
public class OrdersController : ControllerBase
{
    [HttpGet("/orders")]
    public IActionResult List() => Ok();

    [HttpPost("/orders")]
    public IActionResult Create() => Ok();
}

app.MapGet("/health", () => "ok");
