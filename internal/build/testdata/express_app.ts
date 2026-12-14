import express from 'express';

const app = express();
const router = express.Router();

app.get('/products', (req, res) => res.json([]));
router.post('/products', (req, res) => res.json({ id: 1 }));

@Get('inventory')
class InventoryController {}
