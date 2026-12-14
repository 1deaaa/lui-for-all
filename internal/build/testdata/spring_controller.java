@RestController
@RequestMapping
public class ProductController {

    @GetMapping("/products")
    public String list() {
        return "ok";
    }

    @PostMapping("/products")
    public String create() {
        return "created";
    }
}
